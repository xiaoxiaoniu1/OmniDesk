package agentgov

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"gorm.io/gorm"
)

// ReconcileDueOperations 扫描 UNKNOWN 及超时滞留的 PENDING 操作，向工单/会话真实表对账，绝不重放工具。
func (s *Service) ReconcileDueOperations(ctx context.Context) (int, error) {
	if !s.opts.Enabled || s.opts.ShadowOnly {
		return 0, nil
	}

	db := s.db.WithContext(ctx)
	var candidates []model.AgentOperation
	if err := s.dueReconciliation(db, time.Now()).
		Omit("arguments_summary", "result_observation").
		Order("next_retry_at ASC, id ASC").Limit(s.opts.BatchSize).Find(&candidates).Error; err != nil {
		return 0, err
	}
	processed := 0
	for i := range candidates {
		op := &candidates[i]
		now := time.Now()
		ok, err := s.claim(s.dueReconciliation(db, now).Where("status = ?", op.Status), op, now, "status", OpUnknown)
		if err != nil {
			return processed, err
		}
		if !ok {
			continue
		}
		if err := s.reconcileClaim(ctx, op); err != nil {
			return processed, err
		}
		processed++
	}
	return processed, nil
}

func (s *Service) dueReconciliation(db *gorm.DB, now time.Time) *gorm.DB {
	stale := now.Add(-s.opts.PendingStaleDuration)
	return db.Model(&model.AgentOperation{}).
		Where("((status = ? AND next_retry_at <= ?) OR (status = ? AND created_at <= ? AND (attempts = 0 OR updated_at <= ?)))",
			OpUnknown, now, OpPending, stale, stale).
		Where("lease_until IS NULL OR lease_until < ?", now)
}

func (s *Service) reconcileClaim(ctx context.Context, op *model.AgentOperation) error {
	status, ref, result, code := s.reconcileSingle(ctx, op)
	db := s.db.WithContext(ctx)
	updates := s.outcome(op, status, code)
	switch status {
	case OpSuccess:
		updates["result_status"], updates["external_ref"] = result, ref
		return s.saveSuccess(db, op.OperationID, op, updates, time.Now())
	case OpFailed:
		updates["next_retry_at"] = time.Now().Add(s.opts.ReconcileBackoff)
	}
	return owned(db, op).Where("status = ?", OpUnknown).Updates(updates).Error
}

func (s *Service) reconcileSingle(ctx context.Context, op *model.AgentOperation) (status, extRef, resultStatus, errCode string) {
	switch op.OperationKind {
	case KindWorkOrderCreate:
		if s.ticketSvc == nil {
			return OpUnknown, "", "", "NO_TICKET_SERVICE"
		}
		if id, ok := parsePositiveLong(op.ExternalRef); ok {
			if view, err := s.ticketSvc.FindForReconcileByID(ctx, op.CustomerID, id); err == nil && view != nil {
				return OpSuccess, strconv.FormatInt(view.WorkOrderID, 10), "CREATED", ""
			}
		}
		sceneCode := extractSceneFromBusinessKey(op.BusinessKey)
		view, err := s.ticketSvc.FindForReconcileByKey(ctx, op.BusinessKey, op.CustomerID, op.SourceMessageID, sceneCode)
		if err != nil {
			return OpUnknown, "", "", "RECONCILE_DB_ERROR"
		}
		if view != nil {
			return OpSuccess, strconv.FormatInt(view.WorkOrderID, 10), "CREATED", ""
		}
		if s.isTaskFinished(ctx, op.TaskID) {
			return OpFailed, "", "", "WORK_ORDER_NOT_LANDED"
		}
		return OpUnknown, "", "", "WORK_ORDER_NOT_FOUND_YET"

	case KindWorkOrderCancel:
		if s.ticketSvc == nil {
			return OpUnknown, "", "", "NO_TICKET_SERVICE"
		}
		targetID, ok := parsePositiveLong(op.ExternalRef)
		if !ok {
			targetID, ok = parsePositiveLong(strings.TrimPrefix(op.BusinessKey, "wo:"))
		}
		if ok {
			if view, err := s.ticketSvc.FindForReconcileByID(ctx, op.CustomerID, targetID); err == nil && view != nil {
				if strings.EqualFold(view.Status, string(ticket.StatusCancelled)) {
					return OpSuccess, strconv.FormatInt(view.WorkOrderID, 10), "CANCELLED", ""
				}
				if s.isTaskFinished(ctx, op.TaskID) {
					return OpFailed, "", "", "CANCEL_NOT_APPLIED"
				}
			}
		}
		return OpUnknown, "", "", "CANCEL_UNCONFIRMED"

	case KindHumanHandoff:
		if op.ConversationID != "" {
			var sess model.IMSession
			err := s.db.WithContext(ctx).
				Where("conversation_id = ? AND status = 'OPEN'", op.ConversationID).
				Order("id DESC").
				First(&sess).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return OpUnknown, "", "", "RECONCILE_DB_ERROR"
			}
			if err == nil && (sess.Mode == "QUEUEING" || sess.Mode == "HUMAN_AGENT") {
				return OpSuccess, sess.SessionID, sess.Mode, ""
			}
		}
		if s.isTaskFinished(ctx, op.TaskID) {
			return OpFailed, "", "", "HANDOFF_NOT_APPLIED"
		}
		return OpUnknown, "", "", "HANDOFF_UNCONFIRMED"

	default:
		return OpUnknown, "", "", "UNSUPPORTED_RECONCILE_KIND"
	}
}

func (s *Service) isTaskFinished(ctx context.Context, taskID string) bool {
	if strings.TrimSpace(taskID) == "" {
		return false
	}
	var task model.AgentTask
	if err := s.db.WithContext(ctx).Select("status").Where("task_id = ?", taskID).First(&task).Error; err != nil {
		return false
	}
	return task.Status == TaskSucceeded || task.Status == TaskFailed || task.Status == TaskAbandoned
}
