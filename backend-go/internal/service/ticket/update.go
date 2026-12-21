package ticket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

func (s *Service) updateBug(ctx context.Context, actor ActorContext, id int64, input map[string]any) (*CreateResult, error) {
	return inTransaction(s.db.WithContext(ctx), func(tx *gorm.DB) (*CreateResult, error) {
		order, err := lockedOrder(tx, id, "")
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if order == nil || order.CustomerID != actor.CustomerID || order.SceneCode != string(SceneBugGeneral) {
			return failedCreate("FORBIDDEN_OR_NOT_FOUND", "work_order_id", "未找到属于当前用户的可更新 Bug 工单，请核实工单信息，不得新建替代更新。", nil, nil), nil
		}
		if !StatusFromDB(order.Status).IsEditable() {
			return closedUpdate(order), nil
		}
		changes, invalid := validateFields(tx, actor, SceneBugGeneral, input, true)
		if invalid != nil {
			return invalid, nil
		}
		fields, invalid := mergeBugFields(parseJSONMap(order.PayloadJSON), changes)
		if invalid != nil {
			return invalid, nil
		}
		scene, _ := ParseScene(order.SceneCode)
		data, err := encodePayload(scene, fields, changes)
		if err != nil {
			return nil, err
		}
		return saveBugUpdate(tx, order, actor, data)
	})
}

func saveBugUpdate(tx *gorm.DB, order *model.WorkOrder, actor ActorContext, data orderPayload) (*CreateResult, error) {
	now := time.Now()
	err := changeOrder(tx, order, map[string]any{
		"title_summary":           data.title,
		"module_name":             data.module,
		"payload_json":            data.payloadJSON,
		"attachment_ids_json":     data.attachmentJSON,
		"unread_customer_updates": gorm.Expr("unread_customer_updates + 1"),
	}, model.WorkOrderEvent{
		EventType:       "UPDATED",
		ActorType:       "CUSTOMER",
		ActorID:         actor.CustomerID,
		SourceMessageID: sourceMessage(actor.SourceMessageID),
		DiffJSON:        data.diffJSON,
		Note:            "客户补充/修正 Bug 定位信息",
		CreatedAt:       now,
	})
	if errors.Is(err, errVersionConflict) {
		latest, err := lockedOrder(tx, order.ID, "")
		if err != nil {
			return nil, err
		}
		status := StatusFromDB(latest.Status)
		if !status.IsEditable() {
			return closedUpdate(latest), nil
		}
		return failedCreate("CONCURRENT_MODIFICATION", "", fmt.Sprintf("工单刚刚被并发更新（当前状态：%s），请重试补充操作。", status.DisplayName()), nil, nil), nil
	}
	if err != nil {
		return nil, err
	}
	order.TitleSummary, order.ModuleName, order.UpdatedAt = data.title, data.module, now
	return &CreateResult{OK: true, Status: "UPDATED", Message: fmt.Sprintf("工单 #%d 已补充更新", order.ID), WorkOrder: toSummaryItem(order)}, nil
}

func closedUpdate(order *model.WorkOrder) *CreateResult {
	return &CreateResult{
		Status:    "CLOSED",
		ErrorCode: "ORDER_ALREADY_CLOSED",
		WorkOrder: toSummaryItem(order),
		Message:   fmt.Sprintf("该工单当前状态为「%s」，不可修改或重开。", StatusFromDB(order.Status).DisplayName()),
	}
}
