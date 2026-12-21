package eval

import (
	"errors"
	"sync"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
)

var errServiceClosing = errors.New("评测服务关闭，批次已取消")

var _ port.EvalTraceRecorder = (*Service)(nil)

// Service 提供线上 RAG Trace 采集、数据集与 JSONL 用例管理、离线/线上抽样异步评测及双版本对比服务。
type Service struct {
	db           *gorm.DB
	rdb          *redis.Client
	cfg          config.EvalConfig
	faqPort      port.FAQPort
	aiEngine     port.AiEnginePort
	promptReader port.PromptReader

	mu     sync.Mutex
	closed bool
	active *activeRun
	locks  *redislock.Manager
}

// NewService 构造 RAG 可观测性与评测管理服务。
func NewService(
	db *gorm.DB,
	rdb *redis.Client,
	cfg config.EvalConfig,
	faqPort port.FAQPort,
	aiEngine port.AiEnginePort,
	promptReader port.PromptReader,
) *Service {
	if cfg == (config.EvalConfig{}) {
		cfg.Enabled = true
		cfg.TraceEnabled = true
	}
	if cfg.ScoreTimeoutSecs <= 0 {
		cfg.ScoreTimeoutSecs = 60
	}
	if cfg.ScoreConcurrency <= 0 {
		cfg.ScoreConcurrency = 4
	}
	if cfg.TraceRetentionDays == 0 {
		cfg.TraceRetentionDays = 30
	}

	return &Service{
		db:           db,
		rdb:          rdb,
		cfg:          cfg,
		faqPort:      faqPort,
		aiEngine:     aiEngine,
		promptReader: promptReader,
		locks:        redislock.New(rdb),
	}
}

// Close 先关闭准入，再取消并等待正在提交或执行的批次。多个调用者可以同时等待。
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	active := s.active
	s.mu.Unlock()
	if active != nil {
		active.cancel(errServiceClosing)
		<-active.done
	}
}
