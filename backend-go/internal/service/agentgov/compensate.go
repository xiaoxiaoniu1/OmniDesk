package agentgov

import (
	"context"
	"errors"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// CompensateDueTasks 扫描失败/放弃且未对用户展示（user_visible == 0）、已过宽限期的任务，逆序自动撤销可逆副作用。
func (s *Service) CompensateDueTasks(ctx context.Context) (int, error) {
	if !s.opts.Enabled || s.opts.ShadowOnly || !s.opts.CompensationEnabled {
		return 0, nil
	}
	now := time.Now()
	if err := s.enqueueDueTasks(ctx, now); err != nil {
		return 0, err
	}
	return s.executeDueCompensations(ctx, now)
}

func dueCompensations(db *gorm.DB, now time.Time) *gorm.DB {
	return db.Model(&model.AgentOperation{}).Where("status = ?", OpSuccess).
		Where("compensation_status IN ? AND next_retry_at <= ?", []string{CompPending, CompFailed, CompCompensating}, now).
		Where("lease_until IS NULL OR lease_until < ?", now)
}

func (s *Service) executeDueCompensations(ctx context.Context, now time.Time) (int, error) {
	db := s.db.WithContext(ctx)
	var ops []model.AgentOperation
	if err := dueCompensations(db, now).Omit("arguments_summary", "result_observation").
		Order("created_at DESC, id DESC").Limit(s.opts.BatchSize).Find(&ops).Error; err != nil {
		return 0, err
	}
	count := 0
	for i := range ops {
		op := &ops[i]
		now := time.Now()
		ok, err := s.claim(dueCompensations(db, now), op, now, "compensation_status", CompCompensating)
		if err != nil {
			return count, err
		}
		if !ok {
			continue
		}
		status, code := s.compensateSingle(ctx, op)
		updates := s.outcome(op, status, code)
		res := owned(db, op).Where("compensation_status = ?", CompCompensating).Updates(updates)
		if res.Error != nil {
			return count, res.Error
		}
		if status == CompCompensated && res.RowsAffected == 1 {
			count++
			logger.L().Info("Agent 孤儿副作用自动补偿完成",
				zap.String("operationDigest", DigestHex(op.OperationID)), zap.String("taskId", op.TaskID))
		}
	}
	return count, nil
}

func (s *Service) compensateSingle(ctx context.Context, op *model.AgentOperation) (compStatus, errCode string) {
	if op.SideEffectLevel != SideEffectReversible || op.OperationKind != KindWorkOrderCreate || op.ToolName != ToolWorkOrderCreate {
		return CompManual, "IRREVERSIBLE"
	}
	// 领取之后重新核查，任务头缺失或读取失败时不能撤单。
	var task model.AgentTask
	err := s.db.WithContext(ctx).Select("status", "user_visible", "finished_at").Where("task_id = ?", op.TaskID).Take(&task).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return CompManual, "TASK_NOT_FOUND"
	case err != nil:
		return CompFailed, "RECONCILE_DB_ERROR"
	case task.UserVisible != 0:
		return CompManual, "USER_VISIBLE"
	case task.Status != TaskAbandoned && task.Status != TaskFailed:
		return CompManual, "TASK_NOT_FAILED"
	case task.FinishedAt == nil || task.FinishedAt.After(time.Now().Add(-s.opts.CompensationGrace)):
		return CompFailed, "COMPENSATION_GRACE"
	}
	if s.ticketSvc == nil {
		return CompFailed, "NO_TICKET_SERVICE"
	}

	workOrderID, ok := parsePositiveLong(op.ExternalRef)
	if !ok {
		sceneCode := extractSceneFromBusinessKey(op.BusinessKey)
		view, err := s.ticketSvc.FindForReconcileByKey(ctx, op.BusinessKey, op.CustomerID, op.SourceMessageID, sceneCode)
		if err != nil {
			return CompFailed, "RECONCILE_Lookup_FAILED"
		}
		if view != nil {
			workOrderID = view.WorkOrderID
			ok = workOrderID > 0
		}
	}
	if !ok {
		return CompManual, "TARGET_NOT_FOUND"
	}

	leaseCtx, cancel := context.WithDeadline(ctx, *op.LeaseUntil)
	defer cancel()
	res, err := s.ticketSvc.CancelForAgentRollback(leaseCtx, op.CustomerID, workOrderID, op.TaskID, "agent rollback")
	if err != nil {
		return CompFailed, "ROLLBACK_DB_ERROR"
	}
	if res.OK && res.Status == "CANCELLED" {
		return CompCompensated, ""
	}
	if res.Status == "CLOSED" {
		return CompManual, nonEmpty(res.ErrorCode, "ORDER_ALREADY_CLOSED")
	}
	if res.Status == "NOT_FOUND" || res.Status == "FORBIDDEN" {
		return CompManual, nonEmpty(res.ErrorCode, "FORBIDDEN_OR_NOT_FOUND")
	}
	return CompFailed, nonEmpty(res.ErrorCode, "CANCEL_FAILED")
}
