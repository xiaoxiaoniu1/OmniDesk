package faq

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/redis/go-redis/v9"
	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var _ port.FAQPort = (*Service)(nil)

const (
	defaultIndexName = "faq"
	rebuildLockKey   = "faq:index:rebuild:lock"
	hotClickKey      = "faq:hot:click"
	hotExposeKey     = "faq:hot:expose"
	missMarker       = "__MISS__"
)

type l1CacheEntry struct {
	hit        bool
	faqID      string
	matchType  string
	score      float64
	confidence float64
	bridges    []*aiv1.FaqBridgeCandidate
}

// Service 实现 port.FAQPort 与 FAQ 管理端全套业务能力。
type Service struct {
	db     *gorm.DB
	rdb    *redis.Client
	locks  *redislock.Manager
	cfg    config.FAQConfig
	engine *faqengine.Engine

	l1Cache *expirable.LRU[string, l1CacheEntry]
	sf      singleflight.Group

	logCh     chan model.FAQQueryLog
	flushCh   chan chan struct{}
	stopCh    chan struct{}
	wg        sync.WaitGroup
	closed    atomic.Bool
	refreshMu sync.Mutex
}

// NewService 初始化 FAQ 服务、L1 LRU 缓存、异步查询遥测写入协程及后台索引版本巡检。
func NewService(db *gorm.DB, rdb *redis.Client, cfg config.FAQConfig, ragModelsURL string) *Service {
	applyFAQDefaults(&cfg)

	cacheTTL := time.Duration(cfg.HitCacheTTLSeconds) * time.Second
	if cacheTTL <= 0 {
		cacheTTL = 5 * time.Minute
	}
	l1 := expirable.NewLRU[string, l1CacheEntry](cfg.LocalCacheMaxSize, nil, cacheTTL)

	svc := &Service{
		db:      db,
		rdb:     rdb,
		locks:   redislock.New(rdb),
		cfg:     cfg,
		engine:  faqengine.NewEngine(ragModelsURL, 10*time.Second),
		l1Cache: l1,
		logCh:   make(chan model.FAQQueryLog, 2048),
		flushCh: make(chan chan struct{}, 8),
		stopCh:  make(chan struct{}),
	}

	// 1. 启动异步 faq_query_log 批量落库协程
	svc.wg.Add(1)
	go svc.queryLogLoop()

	// 2. 尝试冷启动预加载一次内存快照
	_ = svc.RefreshIndexIfChanged(context.Background(), false)

	// 3. 配置了轮询间隔时启动后台版本热更新协程
	if cfg.IndexRefreshMillis > 0 {
		interval := time.Duration(cfg.IndexRefreshMillis) * time.Millisecond
		if interval < 200*time.Millisecond {
			interval = 200 * time.Millisecond
		}
		svc.wg.Add(1)
		go svc.refreshLoop(interval)
	}

	return svc
}

func applyFAQDefaults(cfg *config.FAQConfig) {
	if cfg.TopK <= 0 {
		cfg.TopK = 10
	}
	if cfg.SuggestionsLimit <= 0 {
		cfg.SuggestionsLimit = 8
	}
	if cfg.HighScore <= 0 {
		cfg.HighScore = 4.0
	}
	if cfg.LowScore <= 0 {
		cfg.LowScore = 0.8
	}
	if cfg.HighMargin <= 0 {
		cfg.HighMargin = 1.10
	}
	if cfg.MinCoverage <= 0 {
		cfg.MinCoverage = 0.45
	}
	if cfg.MinCharSim <= 0 {
		cfg.MinCharSim = 0.30
	}
	if cfg.SemanticHighScore <= 0 {
		cfg.SemanticHighScore = 0.86
	}
	if cfg.SemanticHybridScore <= 0 {
		cfg.SemanticHybridScore = 0.78
	}
	if cfg.SemanticMinGap <= 0 {
		cfg.SemanticMinGap = 0.04
	}
	if cfg.SemanticCandidateScore <= 0 {
		cfg.SemanticCandidateScore = 0.68
	}
	if cfg.SemanticTopK <= 0 {
		cfg.SemanticTopK = 5
	}
	if cfg.RagBridgeLimit <= 0 {
		cfg.RagBridgeLimit = 3
	}
	if cfg.LocalCacheMaxSize <= 0 {
		cfg.LocalCacheMaxSize = 2048
	}
	if cfg.HitCacheTTLSeconds <= 0 {
		cfg.HitCacheTTLSeconds = 300
	}
	if cfg.NegativeCacheTTLSeconds <= 0 {
		cfg.NegativeCacheTTLSeconds = 300
	}
	if cfg.HotTTLDays <= 0 {
		cfg.HotTTLDays = 7
	}
	if cfg.HotTopLimit <= 0 {
		cfg.HotTopLimit = 50
	}
	if cfg.QueryLogRetentionDays == 0 {
		cfg.QueryLogRetentionDays = 90
	}
}

// Engine 返回底层纯 Go Bleve 引擎实例。
func (s *Service) Engine() *faqengine.Engine {
	return s.engine
}

// Version 返回当前进程已加载的 FAQ 快照版本号。
func (s *Service) Version() int64 {
	return s.engine.Version()
}

// Close 优雅停止后台轮询与异步日志协程，并关闭所有内存索引快照。
func (s *Service) Close() error {
	if s == nil || !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(s.stopCh)
	s.wg.Wait()
	return s.engine.Close()
}

// FlushQueryLogs 同步等待队列中待落库的查询日志全部刷入数据库（便于单元测试断言）。
func (s *Service) FlushQueryLogs() {
	if s == nil || s.closed.Load() {
		return
	}
	done := make(chan struct{})
	select {
	case s.flushCh <- done:
		<-done
	case <-s.stopCh:
	}
}

// MatchQuestion 执行多级缓存 + Singleflight 防击穿 + 精确匹配 / Bleve CJK BM25 / 语义召回决策。
func (s *Service) MatchQuestion(ctx context.Context, conversationID, customerID, question, product string) (*port.FAQMatchDecision, error) {
	started := time.Now()
	if !s.cfg.Enabled || strings.TrimSpace(question) == "" {
		return &port.FAQMatchDecision{DirectHit: false, MatchType: "MISS"}, nil
	}

	// 1. 确保内存快照就绪并对提问做确定性文本归一化
	snap := s.ensureSnapshot(ctx)
	if snap == nil {
		return &port.FAQMatchDecision{DirectHit: false, MatchType: "MISS"}, nil
	}
	norm := faqengine.Normalize(question)
	if norm == "" {
		dec := &port.FAQMatchDecision{DirectHit: false, MatchType: "MISS"}
		s.enqueueQueryLog(conversationID, customerID, question, norm, dec, nil, time.Since(started))
		return dec, nil
	}

	ver := snap.Version()
	prodTrim := strings.TrimSpace(product)
	cacheKey := fmt.Sprintf("%d:%s:%s", ver, prodTrim, norm)

	// 2. L1 进程内 Expirable LRU 查询（命中零网络开销）
	if cached, ok := s.l1Cache.Get(cacheKey); ok {
		dec := s.decisionFromCache(snap, cached)
		if dec != nil {
			if dec.DirectHit && dec.MatchedFAQ != nil {
				s.recordHotScoreAsync(hotExposeKey, []string{dec.MatchedFAQ.FAQID})
			}
			s.enqueueQueryLog(conversationID, customerID, question, norm, dec, nil, time.Since(started))
			return dec, nil
		}
	}

	// 3. Singleflight 合并并发同问请求，避免热点突发穿透 Redis 与检索层
	type sfOutcome struct {
		entry    l1CacheEntry
		top2     *float64
		fromL2   bool
	}
	val, _, _ := s.sf.Do(cacheKey, func() (any, error) {
		if cached, ok := s.l1Cache.Get(cacheKey); ok {
			return sfOutcome{entry: cached, fromL2: true}, nil
		}
		// 3a. L2 Redis 正缓存与负缓存查询
		if faqID := s.readRedisHit(ctx, ver, prodTrim, norm); faqID != "" {
			if _, exists := snap.FindByID(faqID); exists {
				entry := l1CacheEntry{
					hit:        true,
					faqID:      faqID,
					matchType:  "CACHE",
					score:      1.0,
					confidence: 1.0,
				}
				s.l1Cache.Add(cacheKey, entry)
				return sfOutcome{entry: entry, fromL2: true}, nil
			}
		}
		if s.readRedisMiss(ctx, ver, prodTrim, norm) {
			bridges := s.collectBridgeCandidates(ctx, snap, question, norm, prodTrim)
			entry := l1CacheEntry{
				hit:       false,
				matchType: "MISS",
				bridges:   bridges,
			}
			s.l1Cache.Add(cacheKey, entry)
			return sfOutcome{entry: entry, fromL2: true}, nil
		}

		// 3b. 标准问与同义问唯一精确匹配
		if item, ok := snap.Exact(norm, prodTrim, s.cfg.MinExactLength); ok && hasNonEmptyAnswer(item) {
			entry := l1CacheEntry{
				hit:        true,
				faqID:      item.FAQID,
				matchType:  "EXACT",
				score:      1.0,
				confidence: 1.0,
			}
			s.l1Cache.Add(cacheKey, entry)
			s.writeRedisHit(ctx, ver, prodTrim, norm, item.FAQID)
			return sfOutcome{entry: entry}, nil
		}

		// 3c. Bleve CJK BM25 检索与可选语义检索融合决策
		bm25Hits := snap.Search(norm, prodTrim, s.cfg.TopK)
		var top2Ptr *float64
		if len(bm25Hits) > 0 {
			t2 := bm25Hits[0].Top2Score
			top2Ptr = &t2
			top1 := bm25Hits[0]
			marginOK := top1.Top2Score <= 0 || (top1.Score/top1.Top2Score >= s.cfg.HighMargin)
			if top1.Score >= s.cfg.HighScore &&
				marginOK &&
				top1.Coverage >= s.cfg.MinCoverage &&
				top1.CharSim >= s.cfg.MinCharSim &&
				hasNonEmptyAnswer(top1.Item) {
				entry := l1CacheEntry{
					hit:        true,
					faqID:      top1.Item.FAQID,
					matchType:  "BM25",
					score:      top1.Score,
					confidence: 0.92,
				}
				s.l1Cache.Add(cacheKey, entry)
				s.writeRedisHit(ctx, ver, prodTrim, norm, top1.Item.FAQID)
				return sfOutcome{entry: entry, top2: top2Ptr}, nil
			}
		}

		var semHits []faqengine.MatchHit
		if s.cfg.SemanticEnabled && snap.HasVectors() {
			if qVec, err := s.engine.EmbedQuery(ctx, question); err == nil && len(qVec) > 0 {
				semHits = snap.SearchSemantic(qVec, prodTrim, s.cfg.SemanticTopK)
				if len(semHits) > 0 {
					sTop1 := semHits[0]
					gapOK := (sTop1.Score - sTop1.Top2Score) >= s.cfg.SemanticMinGap
					hybridOK := len(bm25Hits) > 0 &&
						bm25Hits[0].Item.FAQID == sTop1.Item.FAQID &&
						bm25Hits[0].Score >= s.cfg.LowScore &&
						sTop1.Score >= s.cfg.SemanticHybridScore
					if ((sTop1.Score >= s.cfg.SemanticHighScore && gapOK) || hybridOK) && hasNonEmptyAnswer(sTop1.Item) {
						entry := l1CacheEntry{
							hit:        true,
							faqID:      sTop1.Item.FAQID,
							matchType:  "SEMANTIC",
							score:      sTop1.Score,
							confidence: sTop1.Score,
						}
						s.l1Cache.Add(cacheKey, entry)
						s.writeRedisHit(ctx, ver, prodTrim, norm, sTop1.Item.FAQID)
						return sfOutcome{entry: entry, top2: top2Ptr}, nil
					}
				}
			}
		}

		// 3d. 未达直出阈值：组装灰区桥接候选交给 RAG，并记录负缓存
		bridges := s.mergeBridges(bm25Hits, semHits)
		entry := l1CacheEntry{
			hit:       false,
			matchType: "MISS",
			bridges:   bridges,
		}
		s.l1Cache.Add(cacheKey, entry)
		s.writeRedisMiss(ctx, ver, prodTrim, norm)
		return sfOutcome{entry: entry, top2: top2Ptr}, nil
	})

	out := val.(sfOutcome)
	dec := s.decisionFromEntry(snap, out.entry, out.fromL2)
	if dec.DirectHit && dec.MatchedFAQ != nil {
		s.recordHotScoreAsync(hotExposeKey, []string{dec.MatchedFAQ.FAQID})
	}
	s.enqueueQueryLog(conversationID, customerID, question, norm, dec, out.top2, time.Since(started))
	return dec, nil
}

// GetEnabledByID 按 FAQID 获取已启用词条固定答案，并记录一次点击热度与 CLICK 查询日志。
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
	s.recordHotScoreAsync(hotClickKey, []string{faqID})
	detail := toPortDetail(item)
	return detail, nil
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
	if limit <= 0 {
		limit = s.cfg.SuggestionsLimit
	}
	if limit > 20 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}

	pool := limit * (offset/limit + 2)
	if pool < 20 {
		pool = 20
	}
	if pool > 200 {
		pool = 200
	}
	rows := snap.Suggestions(product, keyword, pool, 0)

	// 融合 Redis 热门点击排序（空时退化保持原 priority DESC 顺序）
	hotIDs := s.topHotFAQIDs(ctx, s.cfg.HotTopLimit)
	if len(hotIDs) > 0 && len(rows) > 1 {
		rank := make(map[string]int, len(hotIDs))
		for idx, id := range hotIDs {
			if _, exists := rank[id]; !exists {
				rank[id] = idx
			}
		}
		sort.SliceStable(rows, func(i, j int) bool {
			ri, oki := rank[rows[i].FAQID]
			if !oki {
				ri = 1 << 30
			}
			rj, okj := rank[rows[j].FAQID]
			if !okj {
				rj = 1 << 30
			}
			return ri < rj
		})
	}

	if offset >= len(rows) {
		return []port.FAQSuggestionItem{}, nil
	}
	end := offset + limit
	if end > len(rows) {
		end = len(rows)
	}
	sliced := rows[offset:end]

	out := make([]port.FAQSuggestionItem, 0, len(sliced))
	exposeIDs := make([]string, 0, len(sliced))
	for _, row := range sliced {
		out = append(out, port.FAQSuggestionItem{
			FAQID:    row.FAQID,
			Question: row.Question,
			Product:  row.Product,
		})
		exposeIDs = append(exposeIDs, row.FAQID)
	}
	s.recordHotScoreAsync(hotExposeKey, exposeIDs)
	return out, nil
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
	if limit <= 0 {
		limit = 6
	}
	if limit > 20 {
		limit = 20
	}
	rows := snap.SearchSuggestions(query, product, limit)
	out := make([]port.FAQSuggestionItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, port.FAQSuggestionItem{
			FAQID:    r.FAQID,
			Question: r.Question,
			Product:  r.Product,
		})
	}
	return out, nil
}

// RecordFeedback 幂等保存用户对 FAQ 回复的有用/无用评价（同一消息重复提交自动覆盖）。
func (s *Service) RecordFeedback(ctx context.Context, customerID, messageID, faqID string, helpful bool) error {
	customerID = strings.TrimSpace(customerID)
	messageID = strings.TrimSpace(messageID)
	faqID = strings.TrimSpace(faqID)
	if customerID == "" || messageID == "" || faqID == "" {
		return errcode.IllegalParam("FAQ 反馈缺少必要字段")
	}
	var helpfulInt int8
	if helpful {
		helpfulInt = 1
	}

	now := time.Now()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing model.FAQFeedback
		err := tx.Where("message_id = ? AND customer_id = ?", messageID, customerID).
			First(&existing).Error
		if err == nil {
			return tx.Model(&model.FAQFeedback{}).
				Where("id = ?", existing.ID).
				Updates(map[string]any{
					"faq_id":  faqID,
					"helpful": helpfulInt,
				}).Error
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		row := model.FAQFeedback{
			FeedbackID: ids.NewID(),
			FAQID:      faqID,
			MessageID:  messageID,
			CustomerID: customerID,
			Helpful:    helpfulInt,
			CreatedAt:  now,
		}
		if createErr := tx.Create(&row).Error; createErr != nil {
			// MySQL 唯一索引并发冲突兜底覆盖更新
			return tx.Model(&model.FAQFeedback{}).
				Where("message_id = ? AND customer_id = ?", messageID, customerID).
				Updates(map[string]any{
					"faq_id":  faqID,
					"helpful": helpfulInt,
				}).Error
		}
		return nil
	})
}

// RefreshIndexIfChanged 检查 faq_index_state.version，当版本变化、首次加载或 force=true 时重建并原子替换内存快照。
func (s *Service) RefreshIndexIfChanged(ctx context.Context, force bool) error {
	if s.db == nil {
		return nil
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	// 1. 读取或初始化默认 faq_index_state 行
	state, err := s.ensureIndexState(ctx)
	if err != nil {
		return err
	}
	curSnap := s.engine.Current()
	if !force && curSnap != nil && curSnap.Version() == state.Version {
		return nil
	}

	// 多实例后台刷新或强制重建时尝试持 Watchdog 分布式锁，避免多节点并发打满向量侧车与状态表；
	// 冷启动（curSnap == nil）时各节点仍需独立加载进程内内存快照。
	var rebuildLease *redislock.Lease
	if s.rdb != nil && s.locks != nil && curSnap != nil {
		lease, lockErr := s.locks.Acquire(ctx, rebuildLockKey, redislock.NewOwner(), redislock.Options{
			Lease:    30 * time.Second,
			Watchdog: true,
		})
		if errors.Is(lockErr, redislock.ErrNotAcquired) && !force {
			return nil
		}
		if lockErr == nil {
			rebuildLease = lease
			defer func() {
				_ = rebuildLease.Release(context.Background())
			}()
		}
	}

	// 2. 加载全表 ENABLED 标准问与对应同义问
	var itemRows []model.FAQItem
	if err := s.db.WithContext(ctx).
		Where("status = ?", "ENABLED").
		Order("id ASC").
		Find(&itemRows).Error; err != nil {
		return err
	}

	var variantRows []model.FAQVariant
	if err := s.db.WithContext(ctx).
		Where("status = ? OR status = ''", "ENABLED").
		Order("id ASC").
		Find(&variantRows).Error; err != nil {
		return err
	}

	variantsByFAQ := make(map[string][]faqengine.VariantDoc, len(itemRows))
	for _, vr := range variantRows {
		variantsByFAQ[vr.FAQID] = append(variantsByFAQ[vr.FAQID], faqengine.VariantDoc{
			VariantID:    vr.VariantID,
			Question:     vr.Question,
			QuestionNorm: vr.QuestionNorm,
			VariantType:  vr.VariantType,
			Weight:       vr.Weight,
		})
	}

	docs := make([]faqengine.DocItem, 0, len(itemRows))
	for _, ir := range itemRows {
		docs = append(docs, faqengine.DocItem{
			FAQID:         ir.FAQID,
			Product:       ir.Product,
			Module:        ir.Module,
			Question:      ir.Question,
			QuestionNorm:  ir.QuestionNorm,
			AnswerShort:   ir.AnswerShort,
			AnswerDetail:  ir.AnswerDetail,
			Keywords:      ir.Keywords,
			SourceURL:     ir.SourceURL,
			SourceArticle: ir.SourceArticle,
			Priority:      ir.Priority,
			Variants:      variantsByFAQ[ir.FAQID],
		})
	}

	// 3. 构建不可变快照并原子切换
	nextSnap, err := s.engine.BuildAndSwap(ctx, state.Version, docs, s.cfg.SemanticEnabled)
	if err != nil {
		return err
	}

	// 4. 仅在仍持有重建租约（或本地无锁模式）时回写文档数与构建完成时间
	if rebuildLease == nil || rebuildLease.Held(ctx) == nil {
		now := time.Now()
		_ = s.db.WithContext(ctx).
			Model(&model.FAQIndexState{}).
			Where("index_name = ?", defaultIndexName).
			Updates(map[string]any{
				"doc_count": nextSnap.Size(),
				"built_at":  &now,
				"status":    "READY",
			}).Error
	}

	logger.L().Info("faq memory index swapped",
		zap.Int64("version", state.Version),
		zap.Int("docCount", nextSnap.Size()),
	)
	return nil
}

func (s *Service) ensureSnapshot(ctx context.Context) *faqengine.Snapshot {
	if snap := s.engine.Current(); snap != nil {
		return snap
	}
	_ = s.RefreshIndexIfChanged(ctx, false)
	return s.engine.Current()
}

func (s *Service) ensureIndexState(ctx context.Context) (*model.FAQIndexState, error) {
	var state model.FAQIndexState
	err := s.db.WithContext(ctx).
		Where("index_name = ?", defaultIndexName).
		First(&state).Error
	if err == nil {
		return &state, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	now := time.Now()
	initRow := model.FAQIndexState{
		IndexName: defaultIndexName,
		Version:   1,
		DocCount:  0,
		BuiltAt:   &now,
		Status:    "READY",
	}
	_ = s.db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "index_name"}},
			DoNothing: true,
		}).
		Create(&initRow).Error

	if err := s.db.WithContext(ctx).
		Where("index_name = ?", defaultIndexName).
		First(&state).Error; err != nil {
		return nil, err
	}
	return &state, nil
}

func (s *Service) bumpIndexVersionTx(tx *gorm.DB) error {
	var state model.FAQIndexState
	err := tx.Where("index_name = ?", defaultIndexName).First(&state).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		now := time.Now()
		return tx.Create(&model.FAQIndexState{
			IndexName: defaultIndexName,
			Version:   2,
			DocCount:  0,
			BuiltAt:   &now,
			Status:    "READY",
		}).Error
	}
	if err != nil {
		return err
	}
	return tx.Model(&model.FAQIndexState{}).
		Where("index_name = ?", defaultIndexName).
		UpdateColumn("version", gorm.Expr("version + 1")).Error
}

func (s *Service) collectBridgeCandidates(ctx context.Context, snap *faqengine.Snapshot, rawQuestion, norm, product string) []*aiv1.FaqBridgeCandidate {
	bm25Hits := snap.Search(norm, product, max(s.cfg.RagBridgeLimit*2, 6))
	var semHits []faqengine.MatchHit
	if s.cfg.SemanticEnabled && snap.HasVectors() {
		if qVec, err := s.engine.EmbedQuery(ctx, rawQuestion); err == nil && len(qVec) > 0 {
			semHits = snap.SearchSemantic(qVec, product, max(s.cfg.RagBridgeLimit*2, 5))
		}
	}
	return s.mergeBridges(bm25Hits, semHits)
}

func (s *Service) mergeBridges(bm25Hits, semHits []faqengine.MatchHit) []*aiv1.FaqBridgeCandidate {
	limit := s.cfg.RagBridgeLimit
	if limit <= 0 {
		limit = 3
	}
	seen := make(map[string]struct{}, limit)
	out := make([]*aiv1.FaqBridgeCandidate, 0, limit)

	for _, hit := range bm25Hits {
		if hit.Item.FAQID == "" {
			continue
		}
		if hit.Score >= s.cfg.LowScore && hit.Coverage >= 0.25 {
			if _, dup := seen[hit.Item.FAQID]; !dup {
				seen[hit.Item.FAQID] = struct{}{}
				out = append(out, toProtoBridge(hit.Item, hit.Score))
				if len(out) >= limit {
					return out
				}
			}
		}
	}
	for _, hit := range semHits {
		if hit.Item.FAQID == "" {
			continue
		}
		if hit.Score >= s.cfg.SemanticCandidateScore {
			if _, dup := seen[hit.Item.FAQID]; !dup {
				seen[hit.Item.FAQID] = struct{}{}
				out = append(out, toProtoBridge(hit.Item, hit.Score))
				if len(out) >= limit {
					return out
				}
			}
		}
	}
	return out
}

func (s *Service) decisionFromCache(snap *faqengine.Snapshot, entry l1CacheEntry) *port.FAQMatchDecision {
	if !entry.hit {
		return &port.FAQMatchDecision{
			DirectHit:        false,
			MatchType:        "MISS",
			BridgeCandidates: cloneBridges(entry.bridges),
		}
	}
	item, ok := snap.FindByID(entry.faqID)
	if !ok || !hasNonEmptyAnswer(item) {
		return nil
	}
	return &port.FAQMatchDecision{
		DirectHit:  true,
		MatchedFAQ: toPortDetail(item),
		MatchType:  "CACHE",
		Score:      entry.score,
		Confidence: entry.confidence,
	}
}

func (s *Service) decisionFromEntry(snap *faqengine.Snapshot, entry l1CacheEntry, fromCache bool) *port.FAQMatchDecision {
	if !entry.hit {
		return &port.FAQMatchDecision{
			DirectHit:        false,
			MatchType:        "MISS",
			BridgeCandidates: cloneBridges(entry.bridges),
		}
	}
	item, ok := snap.FindByID(entry.faqID)
	if !ok || !hasNonEmptyAnswer(item) {
		return &port.FAQMatchDecision{
			DirectHit:        false,
			MatchType:        "MISS",
			BridgeCandidates: cloneBridges(entry.bridges),
		}
	}
	mt := entry.matchType
	if fromCache {
		mt = "CACHE"
	}
	return &port.FAQMatchDecision{
		DirectHit:  true,
		MatchedFAQ: toPortDetail(item),
		MatchType:  mt,
		Score:      entry.score,
		Confidence: entry.confidence,
	}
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

func cloneBridges(src []*aiv1.FaqBridgeCandidate) []*aiv1.FaqBridgeCandidate {
	if len(src) == 0 {
		return nil
	}
	cp := make([]*aiv1.FaqBridgeCandidate, len(src))
	copy(cp, src)
	return cp
}

func hasNonEmptyAnswer(item faqengine.DocItem) bool {
	return strings.TrimSpace(item.AnswerShort) != "" || strings.TrimSpace(item.AnswerDetail) != ""
}

func (s *Service) redisCacheKey(kind string, ver int64, product, norm string) string {
	return fmt.Sprintf("faq:%s:%d:%s", kind, ver, faqengine.SHA256Hex(product+"|"+norm))
}

func (s *Service) readRedisHit(ctx context.Context, ver int64, product, norm string) string {
	if !s.cfg.HitCacheEnabled || s.rdb == nil {
		return ""
	}
	val, err := s.rdb.Get(ctx, s.redisCacheKey("hit", ver, product, norm)).Result()
	if err != nil || val == missMarker {
		return ""
	}
	return strings.TrimSpace(val)
}

func (s *Service) writeRedisHit(ctx context.Context, ver int64, product, norm, faqID string) {
	if !s.cfg.HitCacheEnabled || s.rdb == nil || faqID == "" {
		return
	}
	ttl := time.Duration(max(1, s.cfg.HitCacheTTLSeconds)) * time.Second
	_ = s.rdb.Set(ctx, s.redisCacheKey("hit", ver, product, norm), faqID, ttl).Err()
}

func (s *Service) readRedisMiss(ctx context.Context, ver int64, product, norm string) bool {
	if !s.cfg.NegativeCacheEnabled || s.rdb == nil {
		return false
	}
	n, err := s.rdb.Exists(ctx, s.redisCacheKey("miss", ver, product, norm)).Result()
	return err == nil && n > 0
}

func (s *Service) writeRedisMiss(ctx context.Context, ver int64, product, norm string) {
	if !s.cfg.NegativeCacheEnabled || s.rdb == nil {
		return
	}
	ttl := time.Duration(max(1, s.cfg.NegativeCacheTTLSeconds)) * time.Second
	_ = s.rdb.Set(ctx, s.redisCacheKey("miss", ver, product, norm), "1", ttl).Err()
}

func (s *Service) recordHotScoreAsync(key string, faqIDs []string) {
	if !s.cfg.HotEnabled || s.rdb == nil || len(faqIDs) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(faqIDs))
	unique := make([]string, 0, len(faqIDs))
	for _, id := range faqIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return
	}
	ttl := time.Duration(max(1, s.cfg.HotTTLDays)) * 24 * time.Hour
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		pipe := s.rdb.Pipeline()
		for _, id := range unique {
			pipe.ZIncrBy(ctx, key, 1.0, id)
		}
		pipe.Expire(ctx, key, ttl)
		_, _ = pipe.Exec(ctx)
	}()
}

func (s *Service) topHotFAQIDs(ctx context.Context, limit int) []string {
	if !s.cfg.HotEnabled || s.rdb == nil || limit <= 0 {
		return nil
	}
	vals, err := s.rdb.ZRevRange(ctx, hotClickKey, 0, int64(limit-1)).Result()
	if err != nil {
		return nil
	}
	return vals
}

func (s *Service) enqueueQueryLog(conversationID, customerID, rawQuestion, norm string, dec *port.FAQMatchDecision, top2 *float64, elapsed time.Duration) {
	if !s.cfg.QueryLogEnabled || s.db == nil || s.closed.Load() {
		return
	}
	rawToSave := ""
	if s.cfg.LogRawQuestion {
		runes := []rune(rawQuestion)
		if len(runes) > 1000 {
			runes = runes[:1000]
		}
		rawToSave = string(runes)
	}
	hashSrc := norm
	if hashSrc == "" {
		hashSrc = rawQuestion
	}
	var matchedID *string
	var scorePtr, confPtr *float64
	matchType := "MISS"
	if dec != nil {
		if dec.MatchType != "" {
			matchType = dec.MatchType
		}
		if dec.DirectHit && dec.MatchedFAQ != nil && dec.MatchedFAQ.FAQID != "" {
			id := dec.MatchedFAQ.FAQID
			matchedID = &id
			sc := dec.Score
			cf := dec.Confidence
			scorePtr = &sc
			confPtr = &cf
		}
	}
	row := model.FAQQueryLog{
		QueryID:        ids.NewID(),
		ConversationID: conversationID,
		CustomerID:     customerID,
		RawQuestion:    rawToSave,
		QuestionHash:   faqengine.SHA256Hex(hashSrc),
		MatchedFAQID:   matchedID,
		MatchType:      matchType,
		Score:          scorePtr,
		Top2Score:      top2,
		Confidence:     confPtr,
		LatencyMs:      int(elapsed.Milliseconds()),
		CreatedAt:      time.Now(),
	}
	select {
	case s.logCh <- row:
	default:
		// 遥测队列满时只丢弃遥测，绝不阻塞客户消息主路径
	}
}

func (s *Service) queryLogLoop() {
	defer s.wg.Done()
	const batchCap = 128
	batch := make([]model.FAQQueryLog, 0, batchCap)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	flush := func() {
		for {
			select {
			case item := <-s.logCh:
				batch = append(batch, item)
				if len(batch) >= batchCap {
					s.writeLogBatch(batch)
					batch = batch[:0]
				}
			default:
				if len(batch) > 0 {
					s.writeLogBatch(batch)
					batch = batch[:0]
				}
				return
			}
		}
	}

	for {
		select {
		case item := <-s.logCh:
			batch = append(batch, item)
			if len(batch) >= batchCap {
				s.writeLogBatch(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			if len(batch) > 0 {
				s.writeLogBatch(batch)
				batch = batch[:0]
			}
		case done := <-s.flushCh:
			flush()
			close(done)
		case <-s.stopCh:
			flush()
			for {
				select {
				case done := <-s.flushCh:
					close(done)
				default:
					return
				}
			}
		}
	}
}

func (s *Service) writeLogBatch(rows []model.FAQQueryLog) {
	if s.db == nil || len(rows) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = s.db.WithContext(ctx).CreateInBatches(&rows, 100).Error
}

func (s *Service) refreshLoop(interval time.Duration) {
	defer s.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_ = s.RefreshIndexIfChanged(context.Background(), false)
		case <-s.stopCh:
			return
		}
	}
}

// PurgeExpiredQueryLogs 按保留天数分批清理过期 FAQ 查询日志（兼容 MySQL 与 SQLite）。
func (s *Service) PurgeExpiredQueryLogs(ctx context.Context) (int, error) {
	days := s.cfg.QueryLogRetentionDays
	if days <= 0 || s.db == nil {
		return 0, nil
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	const (
		batchSize  = 500
		maxBatches = 5
	)
	total := 0
	for i := 0; i < maxBatches; i++ {
		var batchIDs []int64
		if err := s.db.WithContext(ctx).
			Model(&model.FAQQueryLog{}).
			Where("created_at < ?", cutoff).
			Order("id ASC").
			Limit(batchSize).
			Pluck("id", &batchIDs).Error; err != nil {
			return total, err
		}
		if len(batchIDs) == 0 {
			break
		}
		res := s.db.WithContext(ctx).
			Where("id IN ?", batchIDs).
			Delete(&model.FAQQueryLog{})
		if res.Error != nil {
			return total, res.Error
		}
		total += int(res.RowsAffected)
		if len(batchIDs) < batchSize {
			break
		}
	}
	return total, nil
}
