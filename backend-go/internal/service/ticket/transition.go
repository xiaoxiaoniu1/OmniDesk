package ticket

import (
	"cmp"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
)

func nextStatus(current Status, req AdminWorkOrderHandleRequest) (Status, error) {
	switch current {
	case StatusCancelled:
		return "", errcode.IllegalParam("该工单已被客户取消，无法继续受理或结案")
	case StatusClosed:
		return "", errcode.IllegalParam("该工单已关闭归档，无法修改状态")
	}
	switch req.Action {
	case "ACCEPT":
		if current != StatusSubmitted {
			return "", errcode.IllegalParam("仅已提交状态的工单可执行受理操作")
		}
		return StatusProcessing, nil
	case "UPDATE_PROGRESS":
		if !current.IsEditable() {
			return "", errcode.IllegalParam("当前状态不允许更新处理进度")
		}
		if req.Progress == "" {
			return "", errcode.IllegalParam("请填写最新处理进度说明")
		}
		return StatusProcessing, nil
	case "COMPLETE":
		if !current.IsEditable() {
			return "", errcode.IllegalParam("当前状态不允许执行处理完成")
		}
		if req.Result == "" {
			return "", errcode.IllegalParam("请填写处理结果说明")
		}
		return StatusCompleted, nil
	case "CLOSE":
		if !current.IsEditable() && current != StatusCompleted {
			return "", errcode.IllegalParam("当前状态不允许关闭工单")
		}
		return StatusClosed, nil
	default:
		return "", errcode.IllegalParam("不支持的处理动作：" + req.Action)
	}
}

func applyStaffAction(tx *gorm.DB, order *model.WorkOrder, staffID string, req AdminWorkOrderHandleRequest) error {
	now := time.Now()
	event := model.WorkOrderEvent{ActorType: "STAFF", ActorID: staffID, Note: req.Note, CreatedAt: now}
	// 备注可以追加到终态工单，不改变版本、经办人或完成时间。
	if req.Action == "ADD_NOTE" {
		if req.Note == "" {
			return errcode.IllegalParam("处理备注不能为空")
		}
		event.EventType = "STAFF_NOTE"
		return recordEvent(tx, order.ID, event)
	}
	current := StatusFromDB(order.Status)
	next, err := nextStatus(current, req)
	if err != nil {
		return err
	}
	changes := staffChanges(*order, staffID, req, next, now)
	event.EventType = "STATUS_CHANGED"
	event.Note = cmp.Or(req.Note, "状态更新为："+next.DisplayName())
	event.DiffJSON, err = staffDiff(order, &changes, req.Action)
	if err != nil {
		return err
	}
	err = changeOrder(tx, order, map[string]any{
		"status":                  changes.Status,
		"assigned_staff_id":       changes.AssignedStaffID,
		"progress":                changes.Progress,
		"result":                  changes.Result,
		"finished_at":             changes.FinishedAt,
		"unread_customer_updates": 0,
	}, event)
	if errors.Is(err, errVersionConflict) {
		return errcode.IllegalParam("工单状态已并发变更，请刷新后重试")
	}
	if err != nil {
		return err
	}
	*order = changes
	return nil
}

func staffChanges(order model.WorkOrder, staffID string, req AdminWorkOrderHandleRequest, next Status, now time.Time) model.WorkOrder {
	if req.Action != "ACCEPT" && order.AssignedStaffID != nil {
		staffID = cmp.Or(strings.TrimSpace(*order.AssignedStaffID), staffID)
	}
	order.AssignedStaffID = &staffID
	previous := strings.TrimSpace(order.Progress)
	order.Progress = clipRunes(cmp.Or(req.Progress, previous), 512)
	order.Result = clipRunes(cmp.Or(req.Result, strings.TrimSpace(order.Result)), 1000)
	if req.Progress == "" || req.Progress == previous {
		switch req.Action {
		case "ACCEPT":
			order.Progress = "客服已受理，正在处理"
		case "COMPLETE":
			order.Progress = "工单已处理完成"
		case "CLOSE":
			order.Progress = "工单已结案关闭"
		}
	}
	if next == StatusCompleted || (next == StatusClosed && order.FinishedAt == nil) {
		order.FinishedAt = &now
	}
	order.Status = string(next)
	order.UnreadCustomerUpdates = 0
	order.UpdatedAt = now
	order.Version++
	return order
}

func staffDiff(before, after *model.WorkOrder, action string) (string, error) {
	diff := map[string]string{"action": action, "fromStatus": string(StatusFromDB(before.Status)), "toStatus": after.Status}
	if after.Progress != strings.TrimSpace(before.Progress) {
		diff["progress"] = after.Progress
	}
	if after.Result != strings.TrimSpace(before.Result) {
		diff["result"] = after.Result
	}
	data, err := json.Marshal(diff)
	return string(data), err
}
