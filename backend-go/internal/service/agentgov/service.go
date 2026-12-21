package agentgov

import (
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"gorm.io/gorm"
)

const (
	TaskRunning   = "RUNNING"
	TaskSucceeded = "SUCCEEDED"
	TaskFailed    = "FAILED"
	TaskAbandoned = "ABANDONED"

	OpPending   = "PENDING"
	OpSuccess   = "SUCCESS"
	OpFailed    = "FAILED"
	OpUnknown   = "UNKNOWN"
	OpManual    = "MANUAL"
	OpAbandoned = "ABANDONED"

	SideEffectReversible   = "REVERSIBLE"
	SideEffectIrreversible = "IRREVERSIBLE"

	CompNone         = "NONE"
	CompPending      = "PENDING"
	CompCompensating = "COMPENSATING"
	CompCompensated  = "COMPENSATED"
	CompFailed       = "FAILED"
	CompManual       = "MANUAL"

	ToolWorkOrderCreate = "cs_work_order_create"
	ToolWorkOrderCancel = "cs_work_order_cancel"
	ToolHumanHandoff    = "request_human_handoff"

	KindWorkOrderCreate = "WORK_ORDER_CREATE"
	KindWorkOrderUpdate = "WORK_ORDER_UPDATE"
	KindWorkOrderCancel = "WORK_ORDER_CANCEL"
	KindHumanHandoff    = "HUMAN_HANDOFF"

	DecisionExecute          = "EXECUTE"
	DecisionReplay           = "REPLAY"
	DecisionPendingReconcile = "PENDING_RECONCILE"

	maxOperationIDLen      = 128
	maxBusinessKeyLen      = 128
	maxArgumentsSummaryLen = 2000
)

// Options 控制 Agent 副作用治理（WAL、对账、孤儿副作用自动补偿、保留期清理）策略参数。
type Options struct {
	Enabled                bool
	ShadowOnly             bool
	CompensationEnabled    bool
	CompensationGrace      time.Duration
	LeaseDuration          time.Duration
	PendingStaleDuration   time.Duration
	ReconcileBackoff       time.Duration
	MaxAttempts            int
	BatchSize              int
	TaskRetentionDays      int
	OperationRetentionDays int
}

// Option 配置函数。
type Option func(*Options)

func WithEnabled(enabled bool) Option {
	return func(o *Options) { o.Enabled = enabled }
}

func WithCompensationEnabled(enabled bool) Option {
	return func(o *Options) { o.CompensationEnabled = enabled }
}

func WithCompensationGrace(d time.Duration) Option {
	return func(o *Options) { o.CompensationGrace = d }
}

func WithLeaseDuration(d time.Duration) Option {
	return func(o *Options) { o.LeaseDuration = d }
}

func WithPendingStaleDuration(d time.Duration) Option {
	return func(o *Options) { o.PendingStaleDuration = d }
}

func WithReconcileBackoff(d time.Duration) Option {
	return func(o *Options) { o.ReconcileBackoff = d }
}

func WithMaxAttempts(n int) Option {
	return func(o *Options) { o.MaxAttempts = n }
}

func WithRetentionDays(taskDays, opDays int) Option {
	return func(o *Options) {
		o.TaskRetentionDays = taskDays
		o.OperationRetentionDays = opDays
	}
}

func defaultOptions() Options {
	return Options{
		Enabled:                true,
		ShadowOnly:             false,
		CompensationEnabled:    true,
		CompensationGrace:      10 * time.Second,
		LeaseDuration:          30 * time.Second,
		PendingStaleDuration:   60 * time.Second,
		ReconcileBackoff:       5 * time.Second,
		MaxAttempts:            5,
		BatchSize:              50,
		TaskRetentionDays:      30,
		OperationRetentionDays: 30,
	}
}

// Service 实现 Agent 任务头与工具副作用操作 WAL 日志、对账及自动回滚补偿。
type Service struct {
	db        *gorm.DB
	ticketSvc *ticket.Service
	opts      Options
}

// NewService 构造 Agent 副作用治理服务。
func NewService(db *gorm.DB, ticketSvc *ticket.Service, opts ...Option) *Service {
	defaults := defaultOptions()
	cfg := defaults
	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = defaults.LeaseDuration
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaults.MaxAttempts
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaults.BatchSize
	}
	return &Service{
		db:        db,
		ticketSvc: ticketSvc,
		opts:      cfg,
	}
}
