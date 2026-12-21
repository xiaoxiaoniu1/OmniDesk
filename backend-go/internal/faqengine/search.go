package faqengine

import (
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine/smartcn"
)

func quantizeNormLength(length int) int {
	if length < 24 {
		return length
	}
	x := length - 24
	width := bits.Len(uint(x))
	var v int
	if width < 4 {
		v = x
	} else {
		shift := width - 4
		v = (x>>shift)&7 | (shift+1)<<3
	}
	if v < 8 {
		return v + 24
	}
	return ((v&7)|8)<<((v>>3)-1) + 24
}

func dotFloat32(a, b []float32) float64 {
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

// prepareScoring 在文档频率统计完毕后预计算各字段的 BM25 长度惩罚。
func (s *Snapshot) prepareScoring() {
	const k1, b = 1.2, 0.75
	for f, stats := range s.fields {
		if stats.count == 0 {
			continue
		}
		avg := float64(stats.totalLength) / float64(stats.count)
		for i := range s.docs {
			field := &s.docs[i].fields[f]
			dl := float64(quantizeNormLength(field.length))
			field.norm = k1 * (1.0 - b + b*(dl/avg))
		}
	}
}

type searchTerm struct {
	text    string
	weights [3]float64
}

// 按首次出现顺序累加分数，避免 map 遍历顺序改变接近阈值的浮点结果。
func (s *Snapshot) queryTerms(tokens []string) []searchTerm {
	counts := frequencies(tokens)
	terms := make([]searchTerm, 0, len(counts))
	for _, token := range tokens {
		mult := counts[token]
		if mult == 0 {
			continue
		}
		delete(counts, token)
		term := searchTerm{text: token}
		for f, stats := range s.fields {
			if df := stats.docFreq[token]; df > 0 {
				idf := math.Log(1.0 + (float64(stats.count-df)+0.5)/(float64(df)+0.5))
				term.weights[f] = fieldBoosts[f] * float64(mult) * idf
			}
		}
		terms = append(terms, term)
	}
	return terms
}

func recallQuery(terms []searchTerm, product string) query.Query {
	queries := make([]query.Query, 0, len(terms)*len(fieldNames))
	for _, term := range terms {
		for _, field := range fieldNames {
			tq := bleve.NewTermQuery(term.text)
			tq.SetField(field)
			queries = append(queries, tq)
		}
	}
	disjunction := bleve.NewDisjunctionQuery(queries...)
	disjunction.SetMin(1)
	if product == "" {
		return disjunction
	}
	filter := bleve.NewTermQuery(product)
	filter.SetField("product")
	return bleve.NewConjunctionQuery(disjunction, filter)
}

func (doc *indexedDocMeta) bm25(terms []searchTerm) float64 {
	var total float64
	for f, field := range doc.fields {
		if field.length == 0 {
			continue
		}
		var score float64
		for i := range terms {
			term := &terms[i]
			if tf := float64(field.freq[term.text]); tf > 0 {
				score += term.weights[f] * (tf / (tf + field.norm))
			}
		}
		total += score
	}
	return total
}

type scoredDoc struct {
	id    int
	score float64
}

func (s *Snapshot) rerank(result *bleve.SearchResult, terms []searchTerm) []scoredDoc {
	ranked := make([]scoredDoc, 0, len(result.Hits))
	for _, hit := range result.Hits {
		id, err := strconv.Atoi(hit.ID)
		if err != nil || id < 0 || id >= len(s.docs) {
			continue
		}
		if score := s.docs[id].bm25(terms); score > 0 {
			ranked = append(ranked, scoredDoc{id, score})
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].id < ranked[j].id
	})
	return ranked
}

func (s *Snapshot) topHits(ranked []scoredDoc, topK int) []MatchHit {
	if len(ranked) == 0 {
		return nil
	}
	ranked = ranked[:min(topK, len(ranked))]
	var top2 float64
	if len(ranked) > 1 {
		top2 = ranked[1].score
	}
	hits := make([]MatchHit, len(ranked))
	for i, candidate := range ranked {
		hits[i] = MatchHit{
			Item:  cloneItem(&s.docs[candidate.id].item),
			Score: candidate.score, Top2Score: top2,
		}
	}
	return hits
}

// Search 先执行 Bleve 多字段倒排召回，精确重排后仅对前 topK 计算覆盖率和字符相似度。
func (s *Snapshot) Search(questionNorm, product string, topK int) []MatchHit {
	if s == nil || s.closed.Load() || questionNorm == "" || topK <= 0 || len(s.docs) == 0 {
		return nil
	}
	terms := s.queryTerms(smartcn.Tokens(questionNorm))
	if len(terms) == 0 {
		return nil
	}
	limit := min(len(s.docs), max(min(topK, len(s.docs))*4, 48))
	query := recallQuery(terms, strings.TrimSpace(product))
	result, err := s.index.Search(bleve.NewSearchRequestOptions(query, limit, 0, false))
	if err != nil || result == nil || len(result.Hits) == 0 {
		return nil
	}
	ranked := s.rerank(result, terms)
	hits := s.topHits(ranked, topK)
	grams := charBigrams(questionNorm)
	for i := range hits {
		doc := &s.docs[ranked[i].id]
		hits[i].Coverage = doc.coverage(terms)
		hits[i].CharSim = charSimilarity(grams, &doc.item)
	}
	return hits
}

// 同义问分别计算覆盖率，不能拼接多个同义问来跨越直答阈值。
func (doc *indexedDocMeta) coverage(terms []searchTerm) float64 {
	overlap := func(freq map[string]int) int {
		count := 0
		for i := range terms {
			if freq[terms[i].text] > 0 {
				count++
			}
		}
		return count
	}
	best := max(overlap(doc.fields[fieldQuestion].freq), overlap(doc.fields[fieldKeywords].freq))
	for _, v := range doc.variants {
		best = max(best, overlap(v))
	}
	return float64(best) / float64(len(terms))
}

type bigrams map[[2]rune]struct{}

func charBigrams(norm string) bigrams {
	grams := make(bigrams, utf8.RuneCountInString(norm))
	var prev rune
	for i, r := range norm {
		if i != 0 {
			grams[[2]rune{prev, r}] = struct{}{}
		}
		prev = r
	}
	if len(grams) == 0 && norm != "" {
		grams[[2]rune{prev, -1}] = struct{}{}
	}
	return grams
}

func (query bigrams) dice(norm string) float64 {
	if norm == "" || len(query) == 0 {
		return 0
	}
	doc := charBigrams(norm)
	common := 0
	for g := range doc {
		if _, ok := query[g]; ok {
			common++
		}
	}
	return float64(2*common) / float64(len(query)+len(doc))
}

func charSimilarity(query bigrams, item *DocItem) float64 {
	best := query.dice(item.QuestionNorm)
	for _, v := range item.Variants {
		best = max(best, query.dice(v.QuestionNorm))
	}
	return best
}

// SearchSemantic 每个 FAQ 仅保留标准问与同义问中的最高余弦相似度。
func (s *Snapshot) SearchSemantic(queryVec []float32, product string, topK int) []MatchHit {
	if s == nil || len(queryVec) == 0 || topK <= 0 || len(s.vectorEntries) == 0 {
		return nil
	}
	product = strings.TrimSpace(product)
	best := make(map[string]float64, len(s.docs))
	for _, entry := range s.vectorEntries {
		item := &s.docs[entry.doc].item
		if len(entry.vec) != len(queryVec) || (product != "" && product != item.Product) {
			continue
		}
		score := dotFloat32(queryVec, entry.vec)
		if prev, ok := best[item.FAQID]; !ok || score > prev {
			best[item.FAQID] = score
		}
	}
	ranked := make([]scoredDoc, 0, len(best))
	for id, score := range best {
		ranked = append(ranked, scoredDoc{s.byID[id], score})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return s.docs[ranked[i].id].item.FAQID < s.docs[ranked[j].id].item.FAQID
	})
	return s.topHits(ranked, topK)
}
