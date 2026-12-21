package faq

import (
	"context"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

var _ port.FAQPort = (*Service)(nil)

// Service 的读请求只持有一次加载的快照。重建、缓存和后台写入各自同步。
type Service struct {
	db          *gorm.DB
	rdb         *redis.Client
	locks       *redislock.Manager
	cfg         config.FAQConfig
	engine      *faqengine.Engine
	l1          *lru.Cache[string, cacheEntry]
	sf          singleflight.Group
	refreshGate chan struct{}

	lifetime  context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup
	workMu    sync.RWMutex // 只在关闭时等待在途的冷查询与快照构建
	logs      *batchWriter[model.FAQQueryLog]
	hot       *batchWriter[hotEvent]
}

func NewService(db *gorm.DB, rdb *redis.Client, cfg config.FAQConfig, ragModelsURL string) *Service {
	applyFAQDefaults(&cfg)
	// 容量已保证为正。逐条校验过期时间，正负缓存不共享 TTL，也不需要永久清扫协程。
	l1, _ := lru.New[string, cacheEntry](cfg.LocalCacheMaxSize)
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		db:          db,
		rdb:         rdb,
		locks:       redislock.New(rdb),
		cfg:         cfg,
		engine:      faqengine.NewEngine(ragModelsURL, 10*time.Second),
		l1:          l1,
		refreshGate: make(chan struct{}, 1),
		lifetime:    ctx,
		cancel:      cancel,
	}
	if cfg.QueryLogEnabled && db != nil {
		s.logs = newBatchWriter(s.writeLogBatch)
	}
	if cfg.HotEnabled && rdb != nil {
		s.hot = newBatchWriter(s.writeHotBatch)
	}
	if err := s.RefreshIndexIfChanged(ctx, false); err != nil {
		logger.L().Warn("FAQ 初始索引加载失败，将按需重试")
	}
	if cfg.IndexRefreshMillis > 0 && db != nil {
		s.wg.Add(1)
		go s.refreshLoop(time.Duration(max(200, cfg.IndexRefreshMillis)) * time.Millisecond)
	}
	return s
}

func positive[T int | float64](v, fallback T) T {
	if v <= 0 {
		return fallback
	}
	return v
}

func applyFAQDefaults(cfg *config.FAQConfig) {
	cfg.TopK = positive(cfg.TopK, 10)
	cfg.SuggestionsLimit = positive(cfg.SuggestionsLimit, 8)
	cfg.HighScore = positive(cfg.HighScore, 4.0)
	cfg.LowScore = positive(cfg.LowScore, 0.8)
	cfg.HighMargin = positive(cfg.HighMargin, 1.10)
	cfg.MinCoverage = positive(cfg.MinCoverage, 0.45)
	cfg.MinCharSim = positive(cfg.MinCharSim, 0.30)
	cfg.SemanticHighScore = positive(cfg.SemanticHighScore, 0.86)
	cfg.SemanticHybridScore = positive(cfg.SemanticHybridScore, 0.78)
	cfg.SemanticMinGap = positive(cfg.SemanticMinGap, 0.04)
	cfg.SemanticCandidateScore = positive(cfg.SemanticCandidateScore, 0.68)
	cfg.SemanticTopK = positive(cfg.SemanticTopK, 5)
	cfg.RagBridgeLimit = positive(cfg.RagBridgeLimit, 3)
	cfg.LocalCacheMaxSize = positive(cfg.LocalCacheMaxSize, 2048)
	cfg.HitCacheTTLSeconds = positive(cfg.HitCacheTTLSeconds, 300)
	cfg.NegativeCacheTTLSeconds = positive(cfg.NegativeCacheTTLSeconds, 300)
	cfg.HotTTLDays = positive(cfg.HotTTLDays, 7)
	cfg.HotTopLimit = positive(cfg.HotTopLimit, 50)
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

// Close 停止接收遥测，等待已入队的数据落库。并发调用者等待同一次关闭完成。
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.cancel()
		s.logs.close()
		s.hot.close()
		s.wg.Wait()
		s.workMu.Lock()
		defer s.workMu.Unlock()
		s.l1.Purge()
		s.closeErr = s.engine.Close()
	})
	return s.closeErr
}
