package faq

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

const (
	hotClickKey  = "faq:hot:click"
	hotExposeKey = "faq:hot:expose"
)

// GetEnabledByID 按 FAQID 获取已启用词条固定答案，并记录一次点击热度。
func (s *Service) GetEnabledByID(ctx context.Context, faqID string) (*port.FAQItemDetail, error) {
	faqID = strings.TrimSpace(faqID)
	if !s.cfg.Enabled || faqID == "" {
		return nil, nil
	}
	snap := s.ensureSnapshot(ctx)
	if snap == nil {
		return nil, nil
	}
	item, ok := snap.FindByID(faqID)
	if !ok || !hasNonEmptyAnswer(item) {
		return nil, nil
	}
	s.recordHot(hotClickKey, []string{faqID})
	return toPortDetail(item), nil
}

// Suggestions 返回融合 Redis ZSet 点击热榜与人工优先级排序的推荐 FAQ 词条。
func (s *Service) Suggestions(ctx context.Context, product string, limit int) ([]port.FAQSuggestionItem, error) {
	return s.SuggestionsWithOffset(ctx, product, "", limit, 0)
}

// SuggestionsWithOffset 支持产品、关键词与偏移量换一批推荐，并用 Redis 热点点击重排顺序。
func (s *Service) SuggestionsWithOffset(ctx context.Context, product, keyword string, limit, offset int) ([]port.FAQSuggestionItem, error) {
	if !s.cfg.Enabled {
		return []port.FAQSuggestionItem{}, nil
	}
	snap := s.ensureSnapshot(ctx)
	if snap == nil {
		return []port.FAQSuggestionItem{}, nil
	}
	limit = min(positive(limit, s.cfg.SuggestionsLimit), 20)
	offset = max(offset, 0)
	if offset >= 200 {
		return []port.FAQSuggestionItem{}, nil
	}
	pool := min(200, max(20, limit*(offset/limit+2)))
	rows := snap.Suggestions(product, keyword, pool, 0)
	if offset >= len(rows) {
		return []port.FAQSuggestionItem{}, nil
	}
	if s.hot != nil && len(rows) > 1 {
		// 热榜读取排在本实例此前提交的点击之后。
		s.hot.flush(ctx)
		ids, err := s.rdb.ZRevRange(ctx, hotClickKey, 0, int64(s.cfg.HotTopLimit-1)).Result()
		if err == nil && len(ids) > 0 {
			rank := make(map[string]int, len(ids))
			for i, id := range ids {
				rank[id] = len(ids) - i
			}
			slices.SortStableFunc(rows, func(a, b faqengine.DocItem) int { return cmp.Compare(rank[b.FAQID], rank[a.FAQID]) })
		}
	}
	rows = rows[offset:min(offset+limit, len(rows))]
	if s.hot != nil {
		ids := make([]string, len(rows))
		for i, r := range rows {
			ids[i] = r.FAQID
		}
		s.recordHot(hotExposeKey, ids)
	}
	return suggestions(rows), nil
}

// SearchSuggestions 在全量已启用词条中做多词安全字面联想（不刷曝光热榜）。
func (s *Service) SearchSuggestions(ctx context.Context, query, product string, limit int) ([]port.FAQSuggestionItem, error) {
	query = strings.TrimSpace(query)
	if !s.cfg.Enabled || query == "" {
		return []port.FAQSuggestionItem{}, nil
	}
	snap := s.ensureSnapshot(ctx)
	if snap == nil {
		return []port.FAQSuggestionItem{}, nil
	}
	limit = min(positive(limit, 6), 20)
	return suggestions(snap.SearchSuggestions(query, product, limit)), nil
}

func suggestions(rows []faqengine.DocItem) []port.FAQSuggestionItem {
	out := make([]port.FAQSuggestionItem, len(rows))
	for i, r := range rows {
		out[i] = port.FAQSuggestionItem{FAQID: r.FAQID, Question: r.Question, Product: r.Product}
	}
	return out
}

type hotEvent struct {
	key string
	ids []string
}

func (s *Service) recordHot(key string, ids []string) {
	if s.hot != nil && len(ids) > 0 {
		s.hot.add(hotEvent{key: key, ids: ids})
	}
}

func (s *Service) writeHotBatch(events []hotEvent) {
	counts := map[string]map[string]int{hotClickKey: {}, hotExposeKey: {}}
	for _, e := range events {
		for _, id := range e.ids {
			counts[e.key][id]++
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	pipe := s.rdb.Pipeline()
	for key, byID := range counts {
		if len(byID) == 0 {
			continue
		}
		for id, n := range byID {
			pipe.ZIncrBy(ctx, key, float64(n), id)
		}
		pipe.Expire(ctx, key, time.Duration(s.cfg.HotTTLDays)*24*time.Hour)
	}
	_, _ = pipe.Exec(ctx)
}
