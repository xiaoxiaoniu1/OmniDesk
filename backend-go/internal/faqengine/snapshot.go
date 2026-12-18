package faqengine

import (
	"sort"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/analysis/lang/cjk"
	"github.com/blevesearch/bleve/v2/search/query"
)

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
	Question string   `json:"question"`
	Variants []string `json:"variants"`
	Keywords []string `json:"keywords"`
	Product  string   `json:"product"`
}

type vectorEntry struct {
	item DocItem
	vec  []float32
}

// Snapshot 是不可变的内存 FAQ 索引快照，持有归一化精确映射表、纯 Go Bleve CJK 内存索引与可选向量表。
type Snapshot struct {
	version       int64
	items         []DocItem
	sorted        []DocItem
	byID          map[string]DocItem
	exactMap      map[string][]DocItem
	vectorEntries []vectorEntry
	index         bleve.Index
	closed        atomic.Bool
}

// BuildSnapshot 基于全量已启用 FAQ 条目与可选预计算向量构建新快照。
func BuildSnapshot(version int64, source []DocItem, vectors map[string][]float32) (*Snapshot, error) {
	// 1. 构建 CJK 分词的内存 Bleve 索引映射
	indexMapping := bleve.NewIndexMapping()
	indexMapping.DefaultAnalyzer = cjk.AnalyzerName

	docMapping := bleve.NewDocumentMapping()
	cjkText := bleve.NewTextFieldMapping()
	cjkText.Analyzer = cjk.AnalyzerName
	cjkText.Store = false

	kwMapping := bleve.NewKeywordFieldMapping()
	kwMapping.Store = false

	docMapping.AddFieldMappingsAt("question", cjkText)
	docMapping.AddFieldMappingsAt("variants", cjkText)
	docMapping.AddFieldMappingsAt("keywords", cjkText)
	docMapping.AddFieldMappingsAt("product", kwMapping)
	indexMapping.DefaultMapping = docMapping

	idx, err := bleve.NewMemOnly(indexMapping)
	if err != nil {
		return nil, err
	}

	// 2. 组装精确映射、ID 字典、向量列表并批量写入 Bleve 内存索引
	items := make([]DocItem, 0, len(source))
	byID := make(map[string]DocItem, len(source))
	exactMap := make(map[string][]DocItem, len(source)*2)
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

		var variantNorms []string
		for i := range item.Variants {
			vNorm := normalizedOrStored(item.Variants[i].Question, item.Variants[i].QuestionNorm)
			item.Variants[i].QuestionNorm = vNorm
			if vNorm != "" {
				exactMap[vNorm] = append(exactMap[vNorm], item)
				variantNorms = append(variantNorms, vNorm)
			}
			if vec := lookupVec(vectors, item.Variants[i].Question); len(vec) > 0 {
				vecEntries = append(vecEntries, vectorEntry{item: item, vec: vec})
			}
		}

		var keywordNorms []string
		if item.Keywords != "" {
			for _, kw := range strings.Split(item.Keywords, "|") {
				if kn := Normalize(kw); kn != "" {
					keywordNorms = append(keywordNorms, kn)
				}
			}
		}

		doc := bleveFAQDoc{
			Question: qNorm,
			Variants: variantNorms,
			Keywords: keywordNorms,
			Product:  item.Product,
		}
		if err := batch.Index(item.FAQID, doc); err != nil {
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
		exactMap:      exactMap,
		vectorEntries: vecEntries,
		index:         idx,
	}, nil
}

func (s *Snapshot) Version() int64     { return s.version }
func (s *Snapshot) Size() int          { return len(s.items) }
func (s *Snapshot) HasVectors() bool   { return len(s.vectorEntries) > 0 }
func (s *Snapshot) IsClosed() bool     { return s.closed.Load() }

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

// Search 基于 Bleve CJK 索引执行多字段加权 BM25 检索，并附带词覆盖率与字符 Dice 相似度。
func (s *Snapshot) Search(questionNorm, product string, topK int) []MatchHit {
	if s == nil || s.closed.Load() || questionNorm == "" || topK <= 0 {
		return nil
	}

	qQuestion := bleve.NewMatchQuery(questionNorm)
	qQuestion.SetField("question")
	qQuestion.SetBoost(3.0)

	qVariants := bleve.NewMatchQuery(questionNorm)
	qVariants.SetField("variants")
	qVariants.SetBoost(2.0)

	qKeywords := bleve.NewMatchQuery(questionNorm)
	qKeywords.SetField("keywords")
	qKeywords.SetBoost(1.5)

	disj := bleve.NewDisjunctionQuery(qQuestion, qVariants, qKeywords)
	disj.SetMin(1)

	var finalQuery query.Query = disj
	if p := strings.TrimSpace(product); p != "" {
		pQuery := bleve.NewTermQuery(p)
		pQuery.SetField("product")
		finalQuery = bleve.NewConjunctionQuery(disj, pQuery)
	}

	req := bleve.NewSearchRequestOptions(finalQuery, topK, 0, false)
	res, err := s.index.Search(req)
	if err != nil || res == nil || len(res.Hits) == 0 {
		return nil
	}

	top2 := 0.0
	if len(res.Hits) > 1 {
		top2 = res.Hits[1].Score
	}

	qTokens := cjkTokens(questionNorm)
	qBigrams := charBigrams(questionNorm)

	hits := make([]MatchHit, 0, len(res.Hits))
	for _, docMatch := range res.Hits {
		item, ok := s.byID[docMatch.ID]
		if !ok {
			continue
		}
		hits = append(hits, MatchHit{
			Item:      item,
			Score:     docMatch.Score,
			Top2Score: top2,
			Coverage:  calcCoverage(qTokens, item),
			CharSim:   calcCharSim(qBigrams, item),
		})
	}
	return hits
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

// cjkTokens 生成与 CJK 分析器一致的二元词（含短词与 ASCII 连续词元），用于覆盖率校验。
func cjkTokens(norm string) map[string]struct{} {
	runes := []rune(norm)
	out := make(map[string]struct{}, len(runes))
	if len(runes) == 0 {
		return out
	}
	if len(runes) == 1 {
		out[string(runes)] = struct{}{}
		return out
	}
	i := 0
	for i < len(runes) {
		if isASCIILetterOrDigit(runes[i]) {
			j := i + 1
			for j < len(runes) && isASCIILetterOrDigit(runes[j]) {
				j++
			}
			out[string(runes[i:j])] = struct{}{}
			i = j
			continue
		}
		if i+1 < len(runes) && !isASCIILetterOrDigit(runes[i+1]) {
			out[string(runes[i:i+2])] = struct{}{}
		} else {
			out[string(runes[i:i+1])] = struct{}{}
		}
		i++
	}
	return out
}

func isASCIILetterOrDigit(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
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

func calcCoverage(queryTokens map[string]struct{}, item DocItem) float64 {
	if len(queryTokens) == 0 {
		return 0
	}
	best := tokenOverlap(queryTokens, cjkTokens(item.QuestionNorm))
	if item.Keywords != "" {
		kwTokens := make(map[string]struct{})
		for _, kw := range strings.Split(item.Keywords, "|") {
			for tok := range cjkTokens(Normalize(kw)) {
				kwTokens[tok] = struct{}{}
			}
		}
		if cov := tokenOverlap(queryTokens, kwTokens); cov > best {
			best = cov
		}
	}
	for _, v := range item.Variants {
		if cov := tokenOverlap(queryTokens, cjkTokens(v.QuestionNorm)); cov > best {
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
