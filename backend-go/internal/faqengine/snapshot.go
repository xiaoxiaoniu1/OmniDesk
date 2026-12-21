package faqengine

import (
	"context"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/blevesearch/bleve/v2"
	_ "github.com/blevesearch/bleve/v2/analysis/analyzer/custom"
	_ "github.com/blevesearch/bleve/v2/analysis/tokenizer/whitespace"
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
	norm   float64
}

type fieldStats struct {
	count       int
	totalLength int
	docFreq     map[string]int
}

type indexedDocMeta struct {
	item     DocItem
	fields   [3]fieldTermStats
	variants []map[string]int
}

type vectorEntry struct {
	doc int
	vec []float32
}

// Snapshot 只保存一份词条。精确匹配、推荐、向量和 Bleve 共用 docs 下标。
type Snapshot struct {
	version       int64
	docs          []indexedDocMeta
	sorted        []int
	byID          map[string]int
	exactMap      map[string][]int
	fields        [3]fieldStats
	vectorEntries []vectorEntry
	index         bleve.Index
	closed        atomic.Bool
}

func newTextIndex() (bleve.Index, error) {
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

	return bleve.NewMemOnly(indexMapping)
}

// BuildSnapshot 隔离调用方可变的切片。Engine 内部的缓存向量已经归引擎独占。
func BuildSnapshot(version int64, source []DocItem, vectors map[string][]float32) (*Snapshot, error) {
	owned := make(map[string][]float32, len(vectors))
	for text, vec := range vectors {
		owned[text] = slices.Clone(vec)
	}
	return buildSnapshot(context.Background(), version, source, owned)
}

func buildSnapshot(ctx context.Context, version int64, items []DocItem, vectors map[string][]float32) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	idx, err := newTextIndex()
	if err != nil {
		return nil, err
	}
	s := &Snapshot{
		version:  version,
		index:    idx,
		docs:     make([]indexedDocMeta, 0, len(items)),
		sorted:   make([]int, 0, len(items)),
		byID:     make(map[string]int, len(items)),
		exactMap: make(map[string][]int, len(items)*2),
	}
	for i := range s.fields {
		s.fields[i].docFreq = make(map[string]int, len(items)*4)
	}
	if err := s.indexItems(ctx, items, vectors); err != nil {
		_ = s.Close()
		return nil, err
	}
	s.prepareScoring()
	sort.Slice(s.sorted, func(i, j int) bool {
		a, b := &s.docs[s.sorted[i]].item, &s.docs[s.sorted[j]].item
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		return a.Question < b.Question
	})
	return s, nil
}

func (s *Snapshot) indexItems(ctx context.Context, items []DocItem, vectors map[string][]float32) error {
	batch := s.index.NewBatch()
	for i := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := &items[i]
		if strings.TrimSpace(item.FAQID) == "" {
			continue
		}
		norm := normalizedOrStored(item.Question, item.QuestionNorm)
		if norm == "" {
			continue
		}
		id := len(s.docs)
		s.docs = append(s.docs, indexedDocMeta{item: cloneItem(item)})
		s.sorted = append(s.sorted, id)
		s.byID[item.FAQID] = id
		s.docs[id].item.QuestionNorm = norm
		doc := s.analyze(id, vectors)
		if err := batch.Index(strconv.Itoa(id), doc); err != nil {
			return err
		}
	}
	if batch.Size() == 0 {
		return nil
	}
	return s.index.Batch(batch)
}

func (s *Snapshot) analyze(id int, vectors map[string][]float32) bleveFAQDoc {
	meta := &s.docs[id]
	item := &meta.item
	var tokens [3][]string
	indexQuestion := func(raw, norm string) []string {
		if vec := lookupVec(vectors, raw); len(vec) > 0 {
			s.vectorEntries = append(s.vectorEntries, vectorEntry{doc: id, vec: vec})
		}
		if norm == "" {
			return nil
		}
		s.exactMap[norm] = append(s.exactMap[norm], id)
		return smartcn.Tokens(norm)
	}
	tokens[fieldQuestion] = indexQuestion(item.Question, item.QuestionNorm)
	for i := range item.Variants {
		v := &item.Variants[i]
		v.QuestionNorm = normalizedOrStored(v.Question, v.QuestionNorm)
		terms := indexQuestion(v.Question, v.QuestionNorm)
		if len(terms) > 0 {
			tokens[fieldVariants] = append(tokens[fieldVariants], terms...)
			meta.variants = append(meta.variants, frequencies(terms))
		}
	}
	for _, keyword := range splitKeywords(item.Keywords) {
		tokens[fieldKeywords] = append(tokens[fieldKeywords], smartcn.Tokens(Normalize(keyword))...)
	}
	var joined [3]string
	for f, terms := range tokens {
		if len(terms) == 0 {
			continue
		}
		freq := frequencies(terms)
		meta.fields[f] = fieldTermStats{freq: freq, length: len(terms)}
		stats := &s.fields[f]
		stats.count++
		stats.totalLength += len(terms)
		for term := range freq {
			stats.docFreq[term]++
		}
		joined[f] = strings.Join(terms, " ")
	}
	return bleveFAQDoc{
		Question: joined[fieldQuestion],
		Variants: joined[fieldVariants],
		Keywords: joined[fieldKeywords],
		Product:  item.Product,
	}
}

func frequencies(terms []string) map[string]int {
	freq := make(map[string]int, len(terms))
	for _, term := range terms {
		freq[term]++
	}
	return freq
}

func (s *Snapshot) Version() int64   { return s.version }
func (s *Snapshot) Size() int        { return len(s.docs) }
func (s *Snapshot) HasVectors() bool { return len(s.vectorEntries) > 0 }
func (s *Snapshot) IsClosed() bool   { return s.closed.Load() }

// Close 幂等关闭底层索引。Bleve 自身的读写锁等待进行中的 Search 释放读者。
func (s *Snapshot) Close() error {
	if s == nil || !s.closed.CompareAndSwap(false, true) || s.index == nil {
		return nil
	}
	return s.index.Close()
}

func cloneItem(src *DocItem) DocItem {
	item := *src
	item.Variants = slices.Clone(src.Variants)
	return item
}

func (s *Snapshot) FindByID(faqID string) (DocItem, bool) {
	if s != nil {
		if id, ok := s.byID[faqID]; ok {
			return cloneItem(&s.docs[id].item), true
		}
	}
	return DocItem{}, false
}

// Exact 忽略同一 FAQ 的重复同义问。跨 FAQ 的歧义命中不能直接回答。
func (s *Snapshot) Exact(questionNorm, product string, minExactLen int) (DocItem, bool) {
	if s == nil || questionNorm == "" || (minExactLen > 0 && utf8.RuneCountInString(questionNorm) < minExactLen) {
		return DocItem{}, false
	}
	product = strings.TrimSpace(product)
	var match *DocItem
	for _, id := range s.exactMap[questionNorm] {
		item := &s.docs[id].item
		if product != "" && item.Product != product {
			continue
		}
		if match == nil {
			match = item
		} else if match.FAQID != item.FAQID {
			return DocItem{}, false
		}
	}
	if match == nil {
		return DocItem{}, false
	}
	return cloneItem(match), true
}

func (s *Snapshot) Suggestions(product, keyword string, limit, offset int) []DocItem {
	if s == nil || limit <= 0 {
		return nil
	}
	product = strings.TrimSpace(product)
	keyword = strings.ToLower(strings.TrimSpace(keyword))
	var out []DocItem
	for _, id := range s.sorted {
		item := &s.docs[id].item
		if product != "" && item.Product != product {
			continue
		}
		if keyword != "" && !containsFold(item.Question, keyword) &&
			!containsFold(item.Keywords, keyword) && !containsFold(item.Product, keyword) {
			continue
		}
		if offset > 0 {
			offset--
			continue
		}
		out = append(out, cloneItem(item))
		if len(out) == limit {
			break
		}
	}
	return out
}

func (s *Snapshot) SearchSuggestions(rawQuery, product string, limit int) []DocItem {
	if s == nil || limit <= 0 {
		return nil
	}
	terms := strings.Fields(strings.ToLower(rawQuery))
	if len(terms) == 0 {
		return nil
	}
	product = strings.TrimSpace(product)
	out := make([]DocItem, 0, min(limit, len(s.docs)))
	for _, id := range s.sorted {
		item := &s.docs[id].item
		if (product == "" || item.Product == product) && matchesAllTerms(item, terms) {
			out = append(out, cloneItem(item))
			if len(out) == limit {
				break
			}
		}
	}
	return out
}

func matchesAllTerms(item *DocItem, lowerTerms []string) bool {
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
	if vec := vectors[text]; len(vec) != 0 {
		return vec
	}
	return vectors[strings.TrimSpace(text)]
}

func splitKeywords(raw string) []string {
	if strings.Contains(raw, "|") {
		return strings.Split(raw, "|")
	}
	return strings.Fields(raw)
}
