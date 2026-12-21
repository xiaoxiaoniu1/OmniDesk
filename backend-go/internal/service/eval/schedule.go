package eval

import (
	"context"
	"fmt"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
)

// RecoverOrphanRuns 回收异常退出后无任何实例持有执行锁的僵尸运行态批次。
func (s *Service) RecoverOrphanRuns(ctx context.Context, staleAge time.Duration) (int, error) {
	if !s.cfg.Enabled {
		return 0, nil
	}
	db := s.db.WithContext(ctx)
	q := runningRuns(db)
	if staleAge > 0 {
		q = q.Where("created_at < ?", time.Now().Add(-staleAge))
	}
	// 先固定候选集。检查租约后刚提交的批次不能被本次扫描回收。
	var ids []string
	if err := q.Pluck("run_id", &ids).Error; err != nil || len(ids) == 0 {
		return 0, err
	}
	s.mu.Lock()
	active := s.active != nil
	s.mu.Unlock()
	if active {
		return 0, nil
	}
	if s.rdb != nil {
		held, err := s.rdb.Exists(ctx, RunLockKey).Result()
		if err != nil || held > 0 {
			return 0, err
		}
	}
	now := time.Now()
	res := runningRuns(db).Where("run_id IN ?", ids).Updates(map[string]any{
		"status":        StatusFailed,
		"error_message": "服务重启或执行中断导致评测批次异常终止，请重新发起",
		"finished_at":   now,
	})
	if res.Error != nil {
		return 0, res.Error
	}
	if res.RowsAffected > 0 {
		logger.L().Warn("已回收孤儿 RAG 评测批次", zap.Int64("count", res.RowsAffected))
	}
	return int(res.RowsAffected), nil
}

// ScheduleHandlers 返回 RAG 评测模块供动态定时任务系统统一注册的内置脚本。
func (s *Service) ScheduleHandlers() []port.ScheduleHandler {
	return []port.ScheduleHandler{
		&traceCleanupScheduleHandler{svc: s},
		&orphanRecoverScheduleHandler{svc: s},
	}
}

type traceCleanupScheduleHandler struct {
	svc *Service
}

func (h *traceCleanupScheduleHandler) ScriptCode() string  { return "rag_eval_trace_cleanup" }
func (h *traceCleanupScheduleHandler) DisplayName() string { return "线上 RAG Trace 快照清理" }
func (h *traceCleanupScheduleHandler) DefaultCron() string { return "0 * * * *" }
func (h *traceCleanupScheduleHandler) DefaultDescription() string {
	return "清理超过保留期的线上问答 Trace 快照"
}

func (h *traceCleanupScheduleHandler) Execute(ctx context.Context) (string, error) {
	n, err := h.svc.PurgeExpiredTraces(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("deleted=%d", n), nil
}

type orphanRecoverScheduleHandler struct {
	svc *Service
}

func (h *orphanRecoverScheduleHandler) ScriptCode() string  { return "rag_eval_orphan_recover" }
func (h *orphanRecoverScheduleHandler) DisplayName() string { return "RAG 评测孤儿任务回收" }
func (h *orphanRecoverScheduleHandler) DefaultCron() string { return "* * * * *" }
func (h *orphanRecoverScheduleHandler) DefaultDescription() string {
	return "回收多实例异常退出后残留的孤儿评测运行批次"
}

func (h *orphanRecoverScheduleHandler) Execute(ctx context.Context) (string, error) {
	n, err := h.svc.RecoverOrphanRuns(ctx, 2*time.Minute)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("recovered=%d", n), nil
}

// ScheduleLocks 通过已注册的内置脚本复用应用注入的 Redis 连接。
func (h *orphanRecoverScheduleHandler) ScheduleLocks() *redislock.Manager {
	if h.svc.rdb == nil {
		return nil
	}
	return h.svc.locks
}
