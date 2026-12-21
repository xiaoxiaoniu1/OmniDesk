package faq

import (
	"context"
	"strconv"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

// matchResult 发布后不可变。每个请求独立构造返回的指针和 protobuf 消息。
type matchResult struct {
	detail            *port.FAQItemDetail
	method            string
	score, confidence float64
	top2              *float64
	bridges           []bridge
}

type bridge struct {
	item  faqengine.DocItem
	score float64
}

func (m matchResult) decision() *port.FAQMatchDecision {
	if m.detail != nil {
		detail := *m.detail
		return &port.FAQMatchDecision{
			DirectHit: true, MatchedFAQ: &detail, MatchType: m.method,
			Score: m.score, Confidence: m.confidence,
		}
	}
	d := &port.FAQMatchDecision{MatchType: "MISS"}
	if len(m.bridges) > 0 {
		d.BridgeCandidates = make([]*aiv1.FaqBridgeCandidate, len(m.bridges))
		for i, b := range m.bridges {
			d.BridgeCandidates[i] = toProtoBridge(b.item, b.score)
		}
	}
	return d
}

func (s *Service) MatchQuestion(ctx context.Context, conversationID, customerID, question, product string) (*port.FAQMatchDecision, error) {
	start := time.Now()
	if !s.cfg.Enabled || strings.TrimSpace(question) == "" {
		return &port.FAQMatchDecision{MatchType: "MISS"}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snap := s.ensureSnapshot(ctx)
	if snap == nil {
		return &port.FAQMatchDecision{MatchType: "MISS"}, nil
	}

	norm := faqengine.Normalize(question)
	var result matchResult
	if norm != "" {
		product = strings.TrimSpace(product)
		key := strconv.FormatInt(snap.Version(), 10) + ":" + product + ":" + norm
		var err error
		result, err = s.lookup(ctx, snap, key, question, norm, product)
		if err != nil {
			return nil, err
		}
	}
	if result.detail != nil {
		s.recordHot(hotExposeKey, []string{result.detail.FAQID})
	}
	s.enqueueQueryLog(conversationID, customerID, question, norm, result, time.Since(start))
	return result.decision(), nil
}

func (s *Service) directBM25(h faqengine.MatchHit) bool {
	return h.Score >= s.cfg.HighScore &&
		(h.Top2Score <= 0 || h.Score/h.Top2Score >= s.cfg.HighMargin) &&
		h.Coverage >= s.cfg.MinCoverage && h.CharSim >= s.cfg.MinCharSim &&
		hasNonEmptyAnswer(h.Item)
}

func (s *Service) directSemantic(h faqengine.MatchHit, lexical []faqengine.MatchHit) bool {
	strong := h.Score >= s.cfg.SemanticHighScore && h.Score-h.Top2Score >= s.cfg.SemanticMinGap
	hybrid := len(lexical) > 0 && lexical[0].Item.FAQID == h.Item.FAQID &&
		lexical[0].Score >= s.cfg.LowScore && h.Score >= s.cfg.SemanticHybridScore
	return (strong || hybrid) && hasNonEmptyAnswer(h.Item)
}

// Redis 的负缓存只存 "1"，仍需从同一快照还原灰区候选。语义服务暂时失败时不缓存降级结果。
func (s *Service) retrieve(ctx context.Context, snap *faqengine.Snapshot, question, norm, product string, knownMiss bool) (matchResult, bool) {
	if !knownMiss {
		if item, ok := snap.Exact(norm, product, s.cfg.MinExactLength); ok && hasNonEmptyAnswer(item) {
			return matchResult{detail: toPortDetail(item), method: "EXACT", score: 1, confidence: 1}, true
		}
	}
	lexical := snap.Search(norm, product, s.cfg.TopK)
	var result matchResult
	if !knownMiss && len(lexical) > 0 {
		first := lexical[0]
		second := first.Top2Score
		result.top2 = &second
		if s.directBM25(first) {
			result.detail, result.method = toPortDetail(first.Item), "BM25"
			result.score, result.confidence = first.Score, 0.92
			return result, true
		}
	}
	var semantic []faqengine.MatchHit
	cacheable := true
	if s.cfg.SemanticEnabled && snap.HasVectors() {
		vector, err := s.engine.EmbedQuery(ctx, question)
		cacheable = err == nil && len(vector) > 0
		if cacheable {
			semantic = snap.SearchSemantic(vector, product, s.cfg.SemanticTopK)
		}
		if !knownMiss && len(semantic) > 0 && s.directSemantic(semantic[0], lexical) {
			first := semantic[0]
			result.detail, result.method = toPortDetail(first.Item), "SEMANTIC"
			result.score, result.confidence = first.Score, first.Score
			return result, true
		}
	}
	result.bridges = s.mergeBridges(lexical, semantic)
	return result, cacheable
}

func (s *Service) mergeBridges(lexical, semantic []faqengine.MatchHit) []bridge {
	limit := s.cfg.RagBridgeLimit
	var out []bridge
	seen := make(map[string]bool)
	add := func(h faqengine.MatchHit) bool {
		id := h.Item.FAQID
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, bridge{item: h.Item, score: h.Score})
		}
		return len(out) == limit
	}
	for _, h := range lexical {
		if h.Score >= s.cfg.LowScore && h.Coverage >= 0.25 && add(h) {
			return out
		}
	}
	for _, h := range semantic {
		if h.Score >= s.cfg.SemanticCandidateScore && add(h) {
			break
		}
	}
	return out
}

func toPortDetail(item faqengine.DocItem) *port.FAQItemDetail {
	shortAns := strings.TrimSpace(item.AnswerShort)
	if shortAns == "" {
		shortAns = strings.TrimSpace(item.AnswerDetail)
	}
	return &port.FAQItemDetail{
		FAQID:         item.FAQID,
		Product:       item.Product,
		Question:      item.Question,
		AnswerShort:   shortAns,
		AnswerDetail:  faqengine.MeaningfulDetail(shortAns, item.AnswerDetail),
		SourceURL:     item.SourceURL,
		SourceArticle: item.SourceArticle,
	}
}

func toProtoBridge(item faqengine.DocItem, score float64) *aiv1.FaqBridgeCandidate {
	return &aiv1.FaqBridgeCandidate{
		FaqId:         item.FAQID,
		Product:       item.Product,
		Question:      item.Question,
		AnswerShort:   item.AnswerShort,
		AnswerDetail:  item.AnswerDetail,
		SourceUrl:     item.SourceURL,
		SourceArticle: item.SourceArticle,
		Score:         score,
	}
}

func hasNonEmptyAnswer(item faqengine.DocItem) bool {
	return strings.TrimSpace(item.AnswerShort) != "" || strings.TrimSpace(item.AnswerDetail) != ""
}
