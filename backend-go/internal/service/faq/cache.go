package faq

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
)

type cacheEntry struct {
	result  matchResult
	expires time.Time
}

func (s *Service) local(key string) (matchResult, bool) {
	entry, ok := s.l1.Get(key)
	if !ok || !time.Now().Before(entry.expires) {
		return matchResult{}, false
	}
	return entry.result, true
}

// 合并同版本、同产品、同问法的冷查询。调用方可独立取消，首位请求退出不会取消其他等待者。
func (s *Service) lookup(ctx context.Context, snap *faqengine.Snapshot, key, question, norm, product string) (matchResult, error) {
	if result, ok := s.local(key); ok {
		return result, nil
	}
	wait := s.sf.DoChan(key, func() (any, error) {
		s.workMu.RLock()
		defer s.workMu.RUnlock()
		if err := s.lifetime.Err(); err != nil {
			return matchResult{}, err
		}
		if result, ok := s.local(key); ok {
			return result, nil
		}
		work, cancel := context.WithTimeout(s.lifetime, 5*time.Second)
		defer cancel()
		return s.loadMatch(work, snap, key, question, norm, product), nil
	})
	select {
	case <-ctx.Done():
		return matchResult{}, ctx.Err()
	case <-s.lifetime.Done():
		return matchResult{}, context.Canceled
	case r := <-wait:
		return r.Val.(matchResult), r.Err
	}
}

func (s *Service) loadMatch(ctx context.Context, snap *faqengine.Snapshot, key, question, norm, product string) matchResult {
	hitKey, missKey := s.redisKeys(snap.Version(), product, norm)
	id, knownMiss := s.readRedis(ctx, hitKey, missKey)
	var result matchResult
	if id != "" {
		if item, ok := snap.FindByID(id); ok && (product == "" || item.Product == product) && hasNonEmptyAnswer(item) {
			result = matchResult{detail: toPortDetail(item), method: "CACHE", score: 1, confidence: 1}
		}
	}
	fromRedis := result.detail != nil || knownMiss
	if result.detail == nil {
		var cacheable bool
		result, cacheable = s.retrieve(ctx, snap, question, norm, product, knownMiss)
		if !cacheable {
			return result
		}
	}
	if ctx.Err() != nil || snap != s.engine.Current() {
		return result
	}

	cached := result
	cached.top2 = nil
	ttl := time.Duration(s.cfg.NegativeCacheTTLSeconds) * time.Second
	redisKey, value := missKey, "1"
	if result.detail != nil {
		cached.method = "CACHE"
		ttl = time.Duration(s.cfg.HitCacheTTLSeconds) * time.Second
		redisKey, value = hitKey, result.detail.FAQID
	}
	s.l1.Add(key, cacheEntry{result: cached, expires: time.Now().Add(ttl)})
	if !fromRedis && redisKey != "" {
		// L2 不可用时保留 L1 和本次检索结果。
		_ = s.rdb.Set(ctx, redisKey, value, ttl).Err()
	}
	return result
}

func (s *Service) redisKeys(version int64, product, norm string) (hit, miss string) {
	if s.rdb == nil || (!s.cfg.HitCacheEnabled && !s.cfg.NegativeCacheEnabled) {
		return "", ""
	}
	suffix := strconv.FormatInt(version, 10) + ":" + faqengine.SHA256Hex(product+"|"+norm)
	if s.cfg.HitCacheEnabled {
		hit = "faq:hit:" + suffix
	}
	if s.cfg.NegativeCacheEnabled {
		miss = "faq:miss:" + suffix
	}
	return hit, miss
}

func (s *Service) readRedis(ctx context.Context, hit, miss string) (string, bool) {
	switch {
	case hit != "" && miss != "":
		values, err := s.rdb.MGet(ctx, hit, miss).Result()
		if err != nil {
			return "", false
		}
		id, _ := values[0].(string)
		return strings.TrimSpace(id), values[1] == "1"
	case hit != "":
		id, _ := s.rdb.Get(ctx, hit).Result()
		return strings.TrimSpace(id), false
	case miss != "":
		return "", s.rdb.Get(ctx, miss).Val() == "1"
	default:
		return "", false
	}
}
