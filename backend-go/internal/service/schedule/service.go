package schedule

import (
	"context"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
)

const (
	StatusEnabled  = "ENABLED"
	StatusDisabled = "DISABLED"

	LogStatusSuccess = "SUCCESS"
	LogStatusFailed  = "FAILED"

	maxDescriptionLength = 512
	maxPageSize          = 100
	defaultPollInterval  = 1 * time.Second
	defaultDispatchBatch = 20
	defaultWorkerPoolCap = 4
	defaultRetentionDays = 30
	logPurgeBatchSize    = 500
	logPurgeMaxRounds    = 5
	resultTimeLayout     = "15:04:05.000"
)

// ScriptItem 表示已注册的可选定时任务脚本。
type ScriptItem struct {
	Code               string
	Name               string
	DefaultCron        string
	DefaultDescription string
}

// TaskItem 表示定时任务配置视图。
type TaskItem struct {
	TaskID      string
	Cron        string
	Script      string
	Status      string
	Description string
	NextRunAt   *time.Time
	LastRunAt   *time.Time
	UpdatedBy   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// TaskLogItem 表示单条定时任务执行日志。
type TaskLogItem struct {
	ID         int64
	TaskID     string
	Script     string
	Pod        string
	Status     string
	Result     string
	ExecutedAt time.Time
	FinishedAt *time.Time
	ElapsedMs  int64
}

// TaskLogPage 表示分页后的任务执行日志结果。
type TaskLogPage struct {
	Items    []TaskLogItem
	Total    int64
	Page     int
	PageSize int
}

// Service 管理任务注册表、动态配置和有界执行池。脚本调用在锁外执行。
type Service struct {
	db        *gorm.DB
	isSQLite  bool
	workerSem chan struct{}

	mu               sync.RWMutex
	handlers         map[string]port.ScheduleHandler
	locks            *redislock.Manager
	pollInterval     time.Duration
	logRetentionDays int
	podName          string
	pollChanged      chan struct{}
	polling          context.Context
}

// 内置脚本可在应用组装时提供共享的 Redis 锁管理器。
// 只有数据库的部署仍通过 next_run_at 的条件更新抢占触发时刻。
type lockProvider interface {
	ScheduleLocks() *redislock.Manager
}

// NewService 创建动态定时任务服务并注册传入的内置脚本处理器。
func NewService(db *gorm.DB, handlers ...port.ScheduleHandler) *Service {
	isSQLite := db != nil && db.Dialector != nil && db.Dialector.Name() == "sqlite"
	s := &Service{
		db:               db,
		isSQLite:         isSQLite,
		handlers:         make(map[string]port.ScheduleHandler, len(handlers)),
		pollInterval:     defaultPollInterval,
		pollChanged:      make(chan struct{}, 1),
		logRetentionDays: defaultRetentionDays,
		podName:          resolvePodName(),
		workerSem:        make(chan struct{}, defaultWorkerPoolCap),
	}
	for _, h := range handlers {
		s.RegisterHandler(h)
		if provider, ok := h.(lockProvider); ok && s.locks == nil {
			s.locks = provider.ScheduleLocks()
		}
	}
	return s
}

// RegisterHandler 替换同名脚本。已开始执行的调用保留原处理器。
func (s *Service) RegisterHandler(h port.ScheduleHandler) {
	if h == nil {
		return
	}
	code := strings.TrimSpace(h.ScriptCode())
	if code == "" {
		return
	}
	s.mu.Lock()
	s.handlers[code] = h
	s.mu.Unlock()
}

func (s *Service) handler(code string) port.ScheduleHandler {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.handlers[code]
}

// SetPollInterval 同时通知正在运行的轮询器重置间隔。
func (s *Service) SetPollInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	s.mu.Lock()
	s.pollInterval = d
	s.mu.Unlock()
	select {
	case s.pollChanged <- struct{}{}:
	default:
	}
}

func (s *Service) interval() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pollInterval
}

// SetLogRetentionDays 设置执行日志保留天数（<=0 关闭自动清理）。
func (s *Service) SetLogRetentionDays(days int) {
	s.mu.Lock()
	s.logRetentionDays = days
	s.mu.Unlock()
}

// SetPodName 覆盖当前实例节点标识。
func (s *Service) SetPodName(pod string) {
	if pod = strings.TrimSpace(pod); pod != "" {
		s.mu.Lock()
		s.podName = pod
		s.mu.Unlock()
	}
}

// ListScripts 返回按脚本编码字典序排列的全部已注册定时任务脚本。
func (s *Service) ListScripts() []ScriptItem {
	handlers := s.sortedHandlers()
	out := make([]ScriptItem, 0, len(handlers))
	for _, h := range handlers {
		out = append(out, ScriptItem{
			Code:               h.ScriptCode(),
			Name:               h.DisplayName(),
			DefaultCron:        h.DefaultCron(),
			DefaultDescription: h.DefaultDescription(),
		})
	}
	return out
}

func (s *Service) sortedHandlers() []port.ScheduleHandler {
	s.mu.RLock()
	list := make([]port.ScheduleHandler, 0, len(s.handlers))
	for _, h := range s.handlers {
		list = append(list, h)
	}
	s.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool {
		return list[i].ScriptCode() < list[j].ScriptCode()
	})
	return list
}

func resolvePodName() string {
	if envHost := strings.TrimSpace(os.Getenv("HOSTNAME")); envHost != "" {
		return envHost
	}
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		return strings.TrimSpace(host)
	}
	return "customer-service-local"
}
