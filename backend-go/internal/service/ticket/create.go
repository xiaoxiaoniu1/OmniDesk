package ticket

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CreateOrUpdate 统一处理客户/Agent 建单与 Bug 工单增量补充（payload 含 work_order_id 时走更新，禁止发票场景更新）。
func (s *Service) CreateOrUpdate(ctx context.Context, actor ActorContext, sceneCodeRaw string, payload map[string]any) (*CreateResult, error) {
	if strings.TrimSpace(actor.CustomerID) == "" {
		return failedCreate("UNAUTHORIZED", "", "无法识别当前登录客户身份", nil, nil), nil
	}
	scene, ok := ParseScene(sceneCodeRaw)
	if !ok {
		return failedCreate("INVALID_SCENE_CODE", "scene_code", "不支持的工单场景编码："+strings.TrimSpace(sceneCodeRaw), nil, nil), nil
	}
	if payload == nil {
		return failedCreate("INVALID_PAYLOAD", "payload", "payload 必须为 JSON 对象", nil, nil), nil
	}

	if rawID, hasID := payload["work_order_id"]; hasID {
		if !scene.Updatable {
			return failedCreate(
				"UPDATE_NOT_SUPPORTED",
				"work_order_id",
				fmt.Sprintf("场景 %s 不支持更新工单，仅 bug.general 支持携带 payload.work_order_id 更新。", scene.Code),
				nil,
				[]FieldError{{Field: "work_order_id", Reason: "该场景不支持更新"}},
			), nil
		}
		targetID, validID := ParsePositiveIntID(rawID)
		if !validID {
			return failedCreate(
				"INVALID_WORK_ORDER_ID",
				"work_order_id",
				"work_order_id 必须为正整数（不能传字符串、小数或空值）。",
				nil,
				[]FieldError{{Field: "work_order_id", Reason: "必须为正整数"}},
			), nil
		}
		return s.updateBug(ctx, actor, targetID, payload)
	}

	return s.createOrder(ctx, actor, scene, payload)
}

func (s *Service) createOrder(ctx context.Context, actor ActorContext, scene SceneMeta, input map[string]any) (*CreateResult, error) {
	db := s.db.WithContext(ctx)
	key := buildIdempotencyKey(actor, scene.Code)
	result, err := inTransaction(db, func(tx *gorm.DB) (*CreateResult, error) {
		fields, invalid := validateFields(tx, actor, scene.Code, input, false)
		if invalid != nil {
			return invalid, nil
		}
		data, err := encodePayload(scene, fields, fields)
		if err != nil {
			return nil, err
		}
		if hit, err := replayOrder(tx, key, actor.CustomerID, scene.Code); err != nil || hit != nil {
			return hit, err
		}
		if s.cfg.DedupWindowMinutes > 0 {
			if hit, err := s.activeDuplicate(tx, actor.CustomerID, scene, key, data.dedupHash); err != nil || hit != nil {
				return hit, err
			}
		}
		return insertOrder(tx, actor, scene, key, data)
	})
	if err != nil {
		// 唯一索引竞争后退出原事务，重新读取已提交的同轮次工单。
		if hit, lookupErr := replayOrder(db, key, actor.CustomerID, scene.Code); lookupErr == nil && hit != nil {
			return hit, nil
		}
	}
	return result, err
}

func replayOrder(db *gorm.DB, key, customerID string, scene SceneCode) (*CreateResult, error) {
	var order model.WorkOrder
	err := db.Where("idempotency_key = ?", key).Take(&order).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return replayResult(&order, customerID, scene), nil
}

func replayResult(order *model.WorkOrder, customerID string, scene SceneCode) *CreateResult {
	if order.CustomerID != customerID || order.SceneCode != string(scene) {
		return failedCreate("FORBIDDEN_OR_NOT_FOUND", "", "未找到属于当前用户的工单。", nil, nil)
	}
	return &CreateResult{
		OK:        true,
		Status:    "CREATED",
		WorkOrder: toSummaryItem(order),
		Message:   fmt.Sprintf("工单 #%d（%s）已创建，当前状态：%s", order.ID, order.TicketNo, StatusFromDB(order.Status).DisplayName()),
	}
}

func (s *Service) activeDuplicate(tx *gorm.DB, customerID string, scene SceneMeta, key, hash string) (*CreateResult, error) {
	since := time.Now().Add(-time.Duration(s.cfg.DedupWindowMinutes) * time.Minute)
	var order model.WorkOrder
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("customer_id = ? AND scene_code = ? AND biz_dedup_hash = ? AND status IN ? AND created_at >= ?",
			customerID, scene.Code, hash, []Status{StatusSubmitted, StatusProcessing}, since).
		Order("id DESC").Take(&order).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// 锁定读可能先于事务快照看到另一请求刚提交的同轮次工单。
	if order.IdempotencyKey == key {
		return replayResult(&order, customerID, scene.Code), nil
	}
	return &CreateResult{
		Status:    "DUPLICATE",
		ErrorCode: "DUPLICATE_ACTIVE_ORDER",
		WorkOrder: toSummaryItem(&order),
		Message: fmt.Sprintf("您近期已提交过相同的%s申请（工单 #%d，当前状态：%s），无需重复创建。",
			scene.DisplayName, order.ID, StatusFromDB(order.Status).DisplayName()),
	}, nil
}

func insertOrder(tx *gorm.DB, actor ActorContext, scene SceneMeta, key string, data orderPayload) (*CreateResult, error) {
	now := time.Now()
	order := model.WorkOrder{
		TicketNo:          ids.NewTicketNo(),
		CustomerID:        actor.CustomerID,
		ConversationID:    actor.ConversationID,
		SessionID:         actor.SessionID,
		SourceMessageID:   sourceMessage(actor.SourceMessageID),
		Domain:            string(scene.Domain),
		SceneCode:         string(scene.Code),
		SceneName:         scene.DisplayName,
		TitleSummary:      data.title,
		ModuleName:        data.module,
		Status:            string(StatusSubmitted),
		Progress:          "工单已提交，等待客服受理",
		PayloadJSON:       data.payloadJSON,
		AttachmentIDsJSON: data.attachmentJSON,
		IdempotencyKey:    key,
		BizDedupHash:      data.dedupHash,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := tx.Create(&order).Error; err != nil {
		return nil, err
	}
	err := recordEvent(tx, order.ID, model.WorkOrderEvent{
		EventType:       "CREATED",
		ActorType:       "CUSTOMER",
		ActorID:         actor.CustomerID,
		SourceMessageID: order.SourceMessageID,
		DiffJSON:        data.diffJSON,
		Note:            "客户提交工单",
		CreatedAt:       now,
	})
	if err != nil {
		return nil, err
	}
	return &CreateResult{
		OK:        true,
		Status:    "CREATED",
		WorkOrder: toSummaryItem(&order),
		Message:   fmt.Sprintf("已成功创建%s（工单 #%d，单号 %s）", scene.DisplayName, order.ID, order.TicketNo),
	}, nil
}

func buildIdempotencyKey(actor ActorContext, scene SceneCode) string {
	gen := strings.TrimSpace(actor.GenerationID)
	if gen == "" {
		// 与 BusinessToolService 的 BusinessKey 回退规则一致。
		if source := strings.TrimSpace(actor.SourceMessageID); source != "" {
			gen = actor.CustomerID + ":" + source
		} else {
			gen = ids.NewID()
		}
	}
	return clipRunes(gen+":"+string(scene), 96)
}

func failedCreate(code, field, msg string, missing []string, invalid []FieldError) *CreateResult {
	status := "VALIDATION_ERROR"
	if code == "UNAUTHORIZED" || code == "FORBIDDEN_OR_NOT_FOUND" {
		status = "FORBIDDEN"
	}
	return &CreateResult{
		OK:            false,
		Status:        status,
		ErrorCode:     code,
		Field:         field,
		Message:       msg,
		MissingFields: missing,
		InvalidFields: invalid,
	}
}
