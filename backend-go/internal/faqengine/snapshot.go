package faqengine

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/blevesearch/bleve/v2"
	_ "github.com/blevesearch/bleve/v2/analysis/analyzer/custom"
	_ "github.com/blevesearch/bleve/v2/analysis/tokenizer/whitespace"
	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine/smartcn"
)

const (
	smartCNAnalyzerName = "smartcn_ws"
	fieldQuestion       = 0
	fieldVariants       = 1
	fieldKeywords       = 2
)

var fieldNames = [3]string{"question", "variants", "keywords"}
var fieldBoosts = [3]float64{3.0, 2.0, 1.5}

// VariantDoc 表示快照中的单条同义问。
type VariantDoc struct {
	VariantID    string
	Question     string
	QuestionNorm string
	VariantType  string
	Weight       int
}

// DocItem 表示快照中的单条已启用 FAQ 词条。
type DocItem struct {
	FAQID         string
	Product       string
	Module        string
	Question      string
	QuestionNorm  string
	AnswerShort   string
	AnswerDetail  string
	Keywords      string
	SourceURL     string
	SourceArticle string
	Priority      int
	Variants      []VariantDoc
}

// MatchHit 表示单条 BM25 或语义向量召回命中结果。
type MatchHit struct {
	Item      DocItem
	Score     float64
	Top2Score float64
	Coverage  float64
	CharSim   float64
}

type bleveFAQDoc struct {
	Question string `json:"question"`
	Variants string `json:"variants"`
	Keywords string `json:"keywords"`
	Product  string `json:"product"`
}

type fieldTermStats struct {
	freq   map[string]int
	length int
}

type indexedDocMeta struct {
	item        DocItem
	fields      [3]fieldTermStats
	qTokenSet   map[string]struct{}
	kwTokenSet  map[string]struct{}
	varTokenSet []map[string]struct{}
}

type vectorEntry struct {
	item DocItem
	vec  []float32
}

// Snapshot 是不可变的内存 FAQ 索引快照，持有归一化精确映射表、纯 Go SmartCN+Bleve 倒排索引、BM25 统计量与可选向量表。
type Snapshot struct {
	version       int64
	items         []DocItem
	sorted        []DocItem
	byID          map[string]DocItem
	docs          []indexedDocMeta
	docCount      [3]int
	totalFieldLen [3]int
	docFreq       [3]map[string]int
	exactMap      map[string][]DocItem
	vectorEntries []vectorEntry
	index         bleve.Index
	closed        atomic.Bool
}

// BuildSnapshot 基于全量已启用 FAQ 条目与可选预计算向量构建新快照。
func BuildSnapshot(version int64, source []DocItem, vectors map[string][]float32) (*Snapshot, error) {
	// 1. 构建基于纯 Go SmartCN HHMM 预分词词元的内存 Bleve 倒排索引映射
	indexMapping := bleve.NewIndexMapping()
	if err := indexMapping.AddCustomAnalyzer(smartCNAnalyzerName, map[string]any{
		"type":      "custom",
		"tokenizer": "whitespace",
	}); err != nil {
		return nil, err
	}
	indexMapping.DefaultAnalyzer = "keyword"

	docMapping := bleve.NewDocumentMapping()
	smartText := bleve.NewTextFieldMapping()
	smartText.Analyzer = smartCNAnalyzerName
	smartText.Store = false

	kwMapping := bleve.NewKeywordFieldMapping()
	kwMapping.Store = false

	for _, name := range fieldNames {
		docMapping.AddFieldMappingsAt(name, smartText)
	}
	docMapping.AddFieldMappingsAt("product", kwMapping)
	indexMapping.DefaultMapping = docMapping

	idx, err := bleve.NewMemOnly(indexMapping)
	if err != nil {
		return nil, err
	}

	// 2. 组装精确映射、ID 字典、SmartCN 词元频率表、向量列表并批量写入 Bleve 内存索引
	items := make([]DocItem, 0, len(source))
	docs := make([]indexedDocMeta, 0, len(source))
	byID := make(map[string]DocItem, len(source))
	exactMap := make(map[string][]DocItem, len(source)*2)
	var docCount [3]int
	var totalFieldLen [3]int
	var docFreq [3]map[string]int
	for f := 0; f < 3; f++ {
		docFreq[f] = make(map[string]int, len(source)*4)
	}
	var vecEntries []vectorEntry

	batch := idx.NewBatch()
	for _, raw := range source {
		if strings.TrimSpace(raw.FAQID) == "" {
			continue
		}
		qNorm := normalizedOrStored(raw.Question, raw.QuestionNorm)
		if qNorm == "" {
			continue
		}
		item := raw
		item.QuestionNorm = qNorm
		if len(raw.Variants) > 0 {
			cpVars := make([]VariantDoc, len(raw.Variants))
			copy(cpVars, raw.Variants)
			item.Variants = cpVars
		}

		items = append(items, item)
		byID[item.FAQID] = item
		exactMap[qNorm] = append(exactMap[qNorm], item)
		if vec := lookupVec(vectors, item.Question); len(vec) > 0 {
			vecEntries = append(vecEntries, vectorEntry{item: item, vec: vec})
		}

		qTokens := smartcn.Tokens(qNorm)
		var variantTokenLists [][]string
		var varTokenSets []map[string]struct{}
		for i := range item.Variants {
			vNorm := normalizedOrStored(item.Variants[i].Question, item.Variants[i].QuestionNorm)
			item.Variants[i].QuestionNorm = vNorm
			if vNorm != "" {
				exactMap[vNorm] = append(exactMap[vNorm], item)
				vToks := smartcn.Tokens(vNorm)
				variantTokenLists = append(variantTokenLists, vToks)
				varTokenSets = append(varTokenSets, tokenSet(vToks))
			}
			if vec := lookupVec(vectors, item.Variants[i].Question); len(vec) > 0 {
				vecEntries = append(vecEntries, vectorEntry{item: item, vec: vec})
			}
		}

		var kwTokenLists [][]string
		if item.Keywords != "" {
			for _, kw := range splitKeywords(item.Keywords) {
				if kn := Normalize(kw); kn != "" {
					kwTokenLists = append(kwTokenLists, smartcn.Tokens(kn))
				}
			}
		}

		preTokenized := [3][][]string{
			{qTokens},
			variantTokenLists,
			kwTokenLists,
		}
		var fieldJoined [3]string
		meta := indexedDocMeta{
			item:        item,
			qTokenSet:   tokenSet(qTokens),
			varTokenSet: varTokenSets,
		}
		kwSet := make(map[string]struct{})
		for f := 0; f < 3; f++ {
			var allTokens []string
			for _, toks := range preTokenized[f] {
				allTokens = append(allTokens, toks...)
				if f == fieldKeywords {
					for _, tk := range toks {
						kwSet[tk] = struct{}{}
					}
				}
			}
			freq := make(map[string]int, len(allTokens))
			for _, tk := range allTokens {
				freq[tk]++
			}
			meta.fields[f] = fieldTermStats{
				freq:   freq,
				length: len(allTokens),
			}
			if len(allTokens) > 0 {
				docCount[f]++
				totalFieldLen[f] += len(allTokens)
				for tk := range freq {
					docFreq[f][tk]++
				}
			}
			fieldJoined[f] = strings.Join(allTokens, " ")
		}
		meta.kwTokenSet = kwSet

		docIdx := len(docs)
		docs = append(docs, meta)

		doc := bleveFAQDoc{
			Question: fieldJoined[fieldQuestion],
			Variants: fieldJoined[fieldVariants],
			Keywords: fieldJoined[fieldKeywords],
			Product:  item.Product,
		}
		if err := batch.Index(strconv.Itoa(docIdx), doc); err != nil {
			_ = idx.Close()
			return nil, err
		}
	}

	if batch.Size() > 0 {
		if err := idx.Batch(batch); err != nil {
			_ = idx.Close()
			return nil, err
		}
	}

	// 3. 按 priority DESC, question ASC 预排好推荐候选列表
	sorted := make([]DocItem, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Priority != sorted[j].Priority {
			return sorted[i].Priority > sorted[j].Priority
		}
		return sorted[i].Question < sorted[j].Question
	})

	return &Snapshot{
		version:       version,
		items:         items,
		sorted:        sorted,
		byID:          byID,
		docs:          docs,
		docCount:      docCount,
		totalFieldLen: totalFieldLen,
		docFreq:       docFreq,
		exactMap:      exactMap,
		vectorEntries: vecEntries,
		index:         idx,
	}, nil
}

func (s *Snapshot) Version() int64   { return s.version }
func (s *Snapshot) Size() int        { return len(s.items) }
func (s *Snapshot) HasVectors() bool { return len(s.vectorEntries) > 0 }
func (s *Snapshot) IsClosed() bool   { return s.closed.Load() }

// Close 幂等关闭底层 Bleve 内存索引。
func (s *Snapshot) Close() error {
	if s == nil {
		return nil
	}
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	if s.index != nil {
		return s.index.Close()
	}
	return nil
}

// FindByID 按 FAQID 查询快照内的已启用词条。
func (s *Snapshot) FindByID(faqID string) (DocItem, bool) {
	if s == nil || faqID == "" {
		return DocItem{}, false
	}
	item, ok := s.byID[faqID]
	return item, ok
}

// Exact 执行归一化问题精确匹配；仅当唯一命中单条候选时返回 true（避免歧义词误答）。
func (s *Snapshot) Exact(questionNorm, product string, minExactLen int) (DocItem, bool) {
	if s == nil || questionNorm == "" {
		return DocItem{}, false
	}
	if minExactLen > 0 && utf8.RuneCountInString(questionNorm) < minExactLen {
		return DocItem{}, false
	}
	candidates := s.exactMap[questionNorm]
	if len(candidates) == 0 {
		return DocItem{}, false
	}
	if product = strings.TrimSpace(product); product != "" {
		var filtered []DocItem
		for _, c := range candidates {
			if c.Product == product {
				filtered = append(filtered, c)
			}
		}
		candidates = filtered
	}
	// 去重同一 FAQID（标准问与同义问同时命中自身不算冲突）
	var unique DocItem
	seenID := ""
	for _, c := range candidates {
		if seenID == "" {
			seenID = c.FAQID
			unique = c
		} else if seenID != c.FAQID {
			return DocItem{}, false
		}
	}
	if seenID == "" {
		return DocItem{}, false
	}
	return unique, true
}

// Search 基于纯 Go SmartCN HHMM 分词 + Bleve 倒排召回 + 多字段加权 Okapi BM25 评分，并附带词元覆盖率与字符 Dice 相似度。
func (s *Snapshot) Search(questionNorm, product string, topK int) []MatchHit {
	if s == nil || s.closed.Load() || questionNorm == "" || topK <= 0 || len(s.docs) == 0 {
		return nil
	}

	qTokens := smartcn.Tokens(questionNorm)
	if len(qTokens) == 0 {
		return nil
	}

	qCounts := make(map[string]int, len(qTokens))
	termQueries := make([]query.Query, 0, len(qTokens)*3)
	for _, tk := range qTokens {
		qCounts[tk]++
		if qCounts[tk] > 1 {
			continue
		}
		for _, fname := range fieldNames {
			tq := bleve.NewTermQuery(tk)
			tq.SetField(fname)
			termQueries = append(termQueries, tq)
		}
	}
	disj := bleve.NewDisjunctionQuery(termQueries...)
	disj.SetMin(1)

	var finalQuery query.Query = disj
	if p := strings.TrimSpace(product); p != "" {
		pQuery := bleve.NewTermQuery(p)
		pQuery.SetField("product")
		finalQuery = bleve.NewConjunctionQuery(disj, pQuery)
	}

	// 利用 Bleve 内存倒排表快速召回高相关候选集，再执行精确多字段加权 Okapi BM25 重排
	recallLimit := min(len(s.docs), max(topK*4, 48))
	req := bleve.NewSearchRequestOptions(finalQuery, recallLimit, 0, false)
	res, err := s.index.Search(req)
	if err != nil || res == nil || len(res.Hits) == 0 {
		return nil
	}

	type scoredCandidate struct {
		idx   int
		score float64
	}
	scored := make([]scoredCandidate, 0, len(res.Hits))
	const (
		bm25K1 = 1.2
		bm25B  = 0.75
	)

	for _, hit := range res.Hits {
		docIdx, convErr := strconv.Atoi(hit.ID)
		if convErr != nil || docIdx < 0 || docIdx >= len(s.docs) {
			continue
		}
		meta := &s.docs[docIdx]
		totalScore := 0.0
		for f := 0; f < 3; f++ {
			nDocs := s.docCount[f]
			if nDocs == 0 {
				continue
			}
			fStats := meta.fields[f]
			if fStats.length == 0 {
				continue
			}
			avgDL := float64(s.totalFieldLen[f]) / float64(nDocs)
			dl := float64(quantizeNormLength(fStats.length))
			normDenom := bm25K1 * (1.0 - bm25B + bm25B*(dl/avgDL))

			fieldScore := 0.0
			for tk, qMult := range qCounts {
				tf := fStats.freq[tk]
				if tf == 0 {
					continue
				}
				df := s.docFreq[f][tk]
				idf := math.Log(1.0 + (float64(nDocs-df)+0.5)/(float64(df)+0.5))
				weight := fieldBoosts[f] * float64(qMult) * idf
				tfNorm := float64(tf) / (float64(tf) + normDenom)
				fieldScore += weight * tfNorm
			}
			totalScore += fieldScore
		}
		if totalScore > 0 {
			scored = append(scored, scoredCandidate{idx: docIdx, score: totalScore})
		}
	}
	if len(scored) == 0 {
		return nil
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].idx < scored[j].idx
	})
	if len(scored) > topK {
		scored = scored[:topK]
	}

	top2 := 0.0
	if len(scored) > 1 {
		top2 = scored[1].score
	}

	qTokenSet := make(map[string]struct{}, len(qCounts))
	for tk := range qCounts {
		qTokenSet[tk] = struct{}{}
	}
	qBigrams := charBigrams(questionNorm)

	hits := make([]MatchHit, 0, len(scored))
	for _, sc := range scored {
		meta := &s.docs[sc.idx]
		hits = append(hits, MatchHit{
			Item:      meta.item,
			Score:     sc.score,
			Top2Score: top2,
			Coverage:  calcMetaCoverage(qTokenSet, meta),
			CharSim:   calcCharSim(qBigrams, meta.item),
		})
	}
	return hits
}

// quantizeNormLength 对长字段长度做平滑量化（兼容 BM25 短字段精确长度与长句防过度惩罚）。
func quantizeNormLength(length int) int {
	if length < 24 {
		return length
	}
	x := length - 24
	bits := 0
	for n := x; n > 0; n >>= 1 {
		bits++
	}
	var v int
	if bits < 4 {
		v = x
	} else {
		shift := bits - 4
		v = (x>>shift)&7 | (shift+1)<<3
	}
	if v < 8 {
		return v + 24
	}
	return ((v&7)|8)<<((v>>3)-1) + 24
}

// SearchSemantic 在内存预计算向量上按余弦相似度检索 topK。
func (s *Snapshot) SearchSemantic(queryVec []float32, product string, topK int) []MatchHit {
	if s == nil || len(queryVec) == 0 || topK <= 0 || len(s.vectorEntries) == 0 {
		return nil
	}
	product = strings.TrimSpace(product)
	bestByFAQ := make(map[string]float64)
	for _, entry := range s.vectorEntries {
		if len(entry.vec) != len(queryVec) {
			continue
		}
		if product != "" && entry.item.Product != product {
			continue
		}
		sim := dotFloat32(queryVec, entry.vec)
		if prev, exists := bestByFAQ[entry.item.FAQID]; !exists || sim > prev {
			bestByFAQ[entry.item.FAQID] = sim
		}
	}
	if len(bestByFAQ) == 0 {
		return nil
	}

	type scoredID struct {
		id    string
		score float64
	}
	ranked := make([]scoredID, 0, len(bestByFAQ))
	for id, sc := range bestByFAQ {
		ranked = append(ranked, scoredID{id: id, score: sc})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].id < ranked[j].id
	})

	if len(ranked) > topK {
		ranked = ranked[:topK]
	}
	top2 := 0.0
	if len(ranked) > 1 {
		top2 = ranked[1].score
	}
	out := make([]MatchHit, 0, len(ranked))
	for _, r := range ranked {
		item, ok := s.byID[r.id]
		if !ok {
			continue
		}
		out = append(out, MatchHit{
			Item:      item,
			Score:     r.score,
			Top2Score: top2,
		})
	}
	return out
}

// Suggestions 按产品与关键词过滤已排序词条并分页切片。
func (s *Snapshot) Suggestions(product, keyword string, limit, offset int) []DocItem {
	if s == nil || limit <= 0 {
		return nil
	}
	product = strings.TrimSpace(product)
	kwLower := strings.ToLower(strings.TrimSpace(keyword))

	visible := make([]DocItem, 0, len(s.sorted))
	for _, item := range s.sorted {
		if product != "" && item.Product != product {
			continue
		}
		if kwLower != "" &&
			!containsFold(item.Question, kwLower) &&
			!containsFold(item.Keywords, kwLower) &&
			!containsFold(item.Product, kwLower) {
			continue
		}
		visible = append(visible, item)
	}

	if offset < 0 {
		offset = 0
	}
	if offset >= len(visible) {
		return nil
	}
	end := offset + limit
	if end > len(visible) {
		end = len(visible)
	}
	out := make([]DocItem, end-offset)
	copy(out, visible[offset:end])
	return out
}

// SearchSuggestions 按空白拆词做大小写不敏感安全子串联想（避免用户输入触发正则回溯）。
func (s *Snapshot) SearchSuggestions(rawQuery, product string, limit int) []DocItem {
	if s == nil || limit <= 0 {
		return nil
	}
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(rawQuery)))
	if len(terms) == 0 {
		return nil
	}
	product = strings.TrimSpace(product)

	out := make([]DocItem, 0, limit)
	for _, item := range s.sorted {
		if product != "" && item.Product != product {
			continue
		}
		if matchesAllTerms(item, terms) {
			out = append(out, item)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func matchesAllTerms(item DocItem, lowerTerms []string) bool {
	for _, term := range lowerTerms {
		matched := containsFold(item.Question, term) ||
			containsFold(item.Keywords, term) ||
			containsFold(item.Product, term)
		if !matched {
			for _, v := range item.Variants {
				if containsFold(v.Question, term) {
					matched = true
					break
				}
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func containsFold(text, lowerNeedle string) bool {
	if text == "" || lowerNeedle == "" {
		return false
	}
	return strings.Contains(strings.ToLower(text), lowerNeedle)
}

func normalizedOrStored(raw, storedNorm string) string {
	if strings.TrimSpace(raw) != "" {
		if n := Normalize(raw); n != "" {
			return n
		}
	}
	return strings.TrimSpace(storedNorm)
}

func lookupVec(vectors map[string][]float32, text string) []float32 {
	if len(vectors) == 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	return vectors[text]
}

func splitKeywords(raw string) []string {
	if strings.Contains(raw, "|") {
		return strings.Split(raw, "|")
	}
	return strings.Fields(raw)
}

func tokenSet(tokens []string) map[string]struct{} {
	out := make(map[string]struct{}, len(tokens))
	for _, tk := range tokens {
		if tk != "" {
			out[tk] = struct{}{}
		}
	}
	return out
}

func calcMetaCoverage(queryTokens map[string]struct{}, meta *indexedDocMeta) float64 {
	if len(queryTokens) == 0 || meta == nil {
		return 0
	}
	best := tokenOverlap(queryTokens, meta.qTokenSet)
	if len(meta.kwTokenSet) > 0 {
		if cov := tokenOverlap(queryTokens, meta.kwTokenSet); cov > best {
			best = cov
		}
	}
	for _, vSet := range meta.varTokenSet {
		if cov := tokenOverlap(queryTokens, vSet); cov > best {
			best = cov
		}
	}
	return best
}

func tokenOverlap(queryTokens, docTokens map[string]struct{}) float64 {
	if len(queryTokens) == 0 || len(docTokens) == 0 {
		return 0
	}
	hit := 0
	for tok := range queryTokens {
		if _, ok := docTokens[tok]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(queryTokens))
}

func charBigrams(norm string) map[string]struct{} {
	runes := []rune(norm)
	out := make(map[string]struct{}, len(runes))
	if len(runes) < 2 {
		if len(runes) == 1 {
			out[string(runes)] = struct{}{}
		}
		return out
	}
	for i := 0; i+2 <= len(runes); i++ {
		out[string(runes[i:i+2])] = struct{}{}
	}
	return out
}

func calcCharSim(queryBigrams map[string]struct{}, item DocItem) float64 {
	best := diceSim(queryBigrams, charBigrams(item.QuestionNorm))
	for _, v := range item.Variants {
		if v.QuestionNorm != "" {
			if sim := diceSim(queryBigrams, charBigrams(v.QuestionNorm)); sim > best {
				best = sim
			}
		}
	}
	return best
}

func diceSim(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	hit := 0
	for gram := range a {
		if _, ok := b[gram]; ok {
			hit++
		}
	}
	return float64(2*hit) / float64(len(a)+len(b))
}

func dotFloat32(a, b []float32) float64 {
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}
