package ticket

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

// 客户撤单和 Agent 补偿使用同一个状态机，撤销原因和审计身份由各自的入口确定。
type cancellation struct {
	customerID               string
	reason, progress, result string
	event                    model.WorkOrderEvent
}

func cancelFailure(status, code, message string) *CancelResult {
	return &CancelResult{Status: status, ErrorCode: code, Message: message}
}

// Cancel 按 ID 或单号撤回本人尚未完结的 Bug 工单。
func (s *Service) Cancel(ctx context.Context, actor ActorContext, sceneCodeOpt string, workOrderID int64, ticketNo, reason string) (*CancelResult, error) {
	if strings.TrimSpace(actor.CustomerID) == "" {
		return cancelFailure("FORBIDDEN", "UNAUTHORIZED", "无法识别当前登录客户身份"), nil
	}
	if strings.TrimSpace(sceneCodeOpt) != "" {
		scene, ok := ParseScene(sceneCodeOpt)
		if !ok || !scene.Cancellable {
			return cancelFailure("VALIDATION_ERROR", "CANCEL_NOT_SUPPORTED", "仅 bug.general 场景支持取消工单，发票工单提交后不支持取消"), nil
		}
	}
	if workOrderID <= 0 && strings.TrimSpace(ticketNo) == "" {
		return cancelFailure("VALIDATION_ERROR", "INVALID_WORK_ORDER_ID", "必须提供有效的 work_order_id 或 ticket_no"), nil
	}
	note := "用户明确撤回 Bug 反馈"
	if reason = strings.TrimSpace(reason); reason != "" && reason != CancelReasonUser {
		note = "用户撤回 Bug 反馈：" + reason
	}
	request := cancellation{
		customerID: actor.CustomerID,
		reason:     CancelReasonUser,
		progress:   "用户已撤回反馈，工单已取消",
		result:     "用户主动取消",
		event:      model.WorkOrderEvent{ActorType: "CUSTOMER", ActorID: actor.CustomerID, SourceMessageID: sourceMessage(actor.SourceMessageID), Note: note},
	}
	return s.cancel(ctx, workOrderID, ticketNo, request)
}

func (s *Service) CancelForAgentRollback(ctx context.Context, customerID string, workOrderID int64, taskID, note string) (*CancelResult, error) {
	if strings.TrimSpace(customerID) == "" {
		return cancelFailure("FORBIDDEN", "UNAUTHORIZED", "无法识别工单所属客户"), nil
	}
	if workOrderID <= 0 {
		return cancelFailure("VALIDATION_ERROR", "INVALID_WORK_ORDER_ID", "work_order_id 必须为正整数"), nil
	}
	note = strings.TrimSpace(note)
	if note == "" {
		note = "Agent 回滚自动取消"
	}
	request := cancellation{
		customerID: customerID,
		reason:     CancelReasonAgentRollback,
		progress:   "Agent 回退：工单已自动取消",
		result:     "agent rollback",
		event:      model.WorkOrderEvent{ActorType: "SYSTEM", ActorID: CancelActorAgentRollback, Note: note + " taskId=" + strings.TrimSpace(taskID)},
	}
	return s.cancel(ctx, workOrderID, "", request)
}

func (s *Service) cancel(ctx context.Context, id int64, no string, request cancellation) (*CancelResult, error) {
	return inTransaction(s.db.WithContext(ctx), func(tx *gorm.DB) (*CancelResult, error) {
		order, err := lockedOrder(tx, id, no)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if result := request.check(order); result != nil {
			return result, nil
		}

		now := time.Now()
		request.event.EventType = "CANCELLED"
		request.event.DiffJSON = fmt.Sprintf(`{"reason":%q}`, request.reason)
		request.event.CreatedAt = now
		err = changeOrder(tx, order, map[string]any{
			"status":        StatusCancelled,
			"cancel_reason": request.reason,
			"progress":      request.progress,
			"result":        request.result,
			"finished_at":   now,
		}, request.event)
		if errors.Is(err, errVersionConflict) {
			latest, err := lockedOrder(tx, order.ID, "")
			if err != nil {
				return nil, err
			}
			if result := request.check(latest); result != nil {
				return result, nil
			}
			return cancelFailure("VALIDATION_ERROR", "CONCURRENT_MODIFICATION", "工单状态刚刚并发更新，请重试取消。"), nil
		}
		if err != nil {
			return nil, err
		}

		order.Status, order.Progress, order.Result = string(StatusCancelled), request.progress, request.result
		order.FinishedAt, order.UpdatedAt = &now, now
		message := fmt.Sprintf("工单 #%d 已成功取消", order.ID)
		if request.reason == CancelReasonAgentRollback {
			message = "Agent 回退已自动取消孤儿 Bug 工单"
		}
		return &CancelResult{OK: true, Status: "CANCELLED", Message: message, WorkOrder: toSummaryItem(order)}, nil
	})
}

func (c cancellation) check(order *model.WorkOrder) *CancelResult {
	rollback := c.reason == CancelReasonAgentRollback
	if order == nil {
		message := "未找到属于当前用户的工单。"
		if rollback {
			message = "未找到属于该客户的 Bug 工单"
		}
		return cancelFailure("NOT_FOUND", "FORBIDDEN_OR_NOT_FOUND", message)
	}
	if rollback && (order.CustomerID != c.customerID || order.SceneCode != string(SceneBugGeneral)) {
		return cancelFailure("FORBIDDEN", "FORBIDDEN_OR_NOT_FOUND", "未找到属于该客户的 Bug 工单")
	}
	if order.CustomerID != c.customerID {
		return cancelFailure("FORBIDDEN", "FORBIDDEN_OR_NOT_FOUND", "无权操作非本人的工单。")
	}
	scene, ok := ParseScene(order.SceneCode)
	status := StatusFromDB(order.Status)
	result := &CancelResult{WorkOrder: toSummaryItem(order)}
	switch {
	case !ok || !scene.Cancellable:
		result.Status, result.ErrorCode = "VALIDATION_ERROR", "CANCEL_NOT_SUPPORTED"
		result.Message = fmt.Sprintf("场景 %s 不支持用户取消工单，发票工单提交后不支持撤回。", order.SceneCode)
	case status == StatusCancelled:
		result.OK, result.Status = true, "CANCELLED"
		result.Message = fmt.Sprintf("工单 #%d 已处于已取消状态", order.ID)
		if rollback {
			result.Message = "工单已取消"
		}
	case status.IsTerminalClosed():
		result.Status, result.ErrorCode = "CLOSED", "ORDER_ALREADY_CLOSED"
		result.Message = fmt.Sprintf("该工单%s，无法取消。", status.DisplayName())
		if rollback {
			result.Message = fmt.Sprintf("该工单%s，不能自动回滚。", status.DisplayName())
		}
	case !status.IsCancellable():
		if rollback {
			return cancelFailure("VALIDATION_ERROR", "ORDER_NOT_CANCELLABLE", "当前工单状态不支持回滚取消")
		}
		result.Status, result.ErrorCode = "VALIDATION_ERROR", "ORDER_NOT_CANCELLABLE"
		result.Message = fmt.Sprintf("工单当前状态（%s）不支持取消。", status.DisplayName())
	default:
		return nil
	}
	return result
}
