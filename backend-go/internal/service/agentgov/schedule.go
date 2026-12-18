package agentgov

import (
	"context"
	"fmt"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

// ScheduleHandlers 返回 Agent 副作用治理模块供动态定时任务系统统一注册的内置脚本。
func (s *Service) ScheduleHandlers() []port.ScheduleHandler {
	return []port.ScheduleHandler{
		&reconcileScheduleHandler{svc: s},
		&compensateScheduleHandler{svc: s},
		&retentionScheduleHandler{svc: s},
	}
}

type reconcileScheduleHandler struct {
	svc *Service
}

func (h *reconcileScheduleHandler) ScriptCode() string  { return "agent_operation_reconcile" }
func (h *reconcileScheduleHandler) DisplayName() string { return "Agent 未决操作对账" }
func (h *reconcileScheduleHandler) DefaultCron() string { return "*/1 * * * *" }
func (h *reconcileScheduleHandler) DefaultDescription() string {
	return "巡检 UNKNOWN/滞留 PENDING 的 Agent 工具操作并向业务表对账"
}

func (h *reconcileScheduleHandler) Execute(ctx context.Context) (string, error) {
	n, err := h.svc.ReconcileDueOperations(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("reconciled=%d", n), nil
}

type compensateScheduleHandler struct {
	svc *Service
}

func (h *compensateScheduleHandler) ScriptCode() string  { return "agent_operation_compensate" }
func (h *compensateScheduleHandler) DisplayName() string { return "Agent 孤儿副作用自动补偿" }
func (h *compensateScheduleHandler) DefaultCron() string { return "*/1 * * * *" }
func (h *compensateScheduleHandler) DefaultDescription() string {
	return "扫描失败或中断且未对用户展示的 Agent 任务，自动回滚可逆的新建 Bug 工单"
}

func (h *compensateScheduleHandler) Execute(ctx context.Context) (string, error) {
	n, err := h.svc.CompensateDueTasks(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("compensated=%d", n), nil
}

type retentionScheduleHandler struct {
	svc *Service
}

func (h *retentionScheduleHandler) ScriptCode() string  { return "agent_data_retention" }
func (h *retentionScheduleHandler) DisplayName() string { return "Agent 任务与操作日志清理" }
func (h *retentionScheduleHandler) DefaultCron() string { return "30 3 * * *" }
func (h *retentionScheduleHandler) DefaultDescription() string {
	return "按保留期分批清理已终结的 Agent 任务头与 WAL 操作日志"
}

func (h *retentionScheduleHandler) Execute(ctx context.Context) (string, error) {
	n, err := h.svc.CleanupExpired(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("deleted=%d", n), nil
}
