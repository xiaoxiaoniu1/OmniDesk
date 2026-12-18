package ticket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	timeLayout = "2006-01-02 15:04:05"

	CancelReasonUser          = "user_cancelled"
	CancelReasonAgentRollback = "agent_rollback"
	CancelActorAgentRollback  = "agent_rollback"
)

// Service 实现 8 场景客服工单状态机、附件归属核验、10 分钟业务防重、乐观锁并发控制与管理台接口。
type Service struct {
	db         *gorm.DB
	cfg        config.TicketConfig
	kodoSigner *kodo.Signer
}

// NewService 构造工单核心服务实例。
func NewService(db *gorm.DB, cfg config.TicketConfig, kodoSigner *kodo.Signer) *Service {
	if cfg.DedupWindowMinutes == 0 {
		cfg.DedupWindowMinutes = 10
	}
	if cfg.StatusQueryLimit <= 0 {
		cfg.StatusQueryLimit = 5
	}
	if kodoSigner == nil {
		kodoSigner = kodo.NewSigner(config.KodoConfig{})
	}
	return &Service{
		db:         db,
		cfg:        cfg,
		kodoSigner: kodoSigner,
	}
}

// CreateOrUpdate 统一处理客户/Agent 建单与 Bug 工单增量补充（payload 含 work_order_id 时走更新，禁止发票场景更新）。
func (s *Service) CreateOrUpdate(ctx context.Context, actor ActorContext, sceneCodeRaw string, payload map[string]any) (*CreateResult, error) {
	// 1. 校验客户身份与精确场景编码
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

	// 2. 按是否携带 work_order_id 分流创建与更新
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
		return s.doUpdateBugOrder(ctx, actor, scene, targetID, payload)
	}

	return s.doCreateOrder(ctx, actor, scene, payload)
}

func (s *Service) doCreateOrder(ctx context.Context, actor ActorContext, scene SceneMeta, payload map[string]any) (*CreateResult, error) {
	// 1. 执行场景级字段与会话附件归属强校验
	validated := validateSceneCreate(ctx, s.db, scene, actor, payload)
	if !validated.valid {
		firstField := ""
		if len(validated.missingFields) > 0 {
			firstField = validated.missingFields[0]
		} else if len(validated.invalidFields) > 0 {
			firstField = validated.invalidFields[0].Field
		}
		logger.L().Info("工单创建校验未通过",
			zap.String("customerId", actor.CustomerID),
			zap.String("sceneCode", string(scene.Code)),
			zap.String("errorCode", validated.errorCode),
		)
		return failedCreate(validated.errorCode, firstField, validated.message, validated.missingFields, validated.invalidFields), nil
	}

	// 2. 轮次幂等键与 10 分钟短窗业务防重后事务落库
	idempotencyKey := buildIdempotencyKey(actor, scene.Code)
	var result *CreateResult

	txErr := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existed model.WorkOrder
		if err := tx.Where("idempotency_key = ?", idempotencyKey).First(&existed).Error; err == nil {
			result = &CreateResult{
				OK:        true,
				Status:    "CREATED",
				Message:   fmt.Sprintf("工单 #%d（%s）已创建，当前状态：%s", existed.ID, existed.TicketNo, StatusFromDB(existed.Status).DisplayName()),
				WorkOrder: toSummaryItem(&existed),
			}
			return nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		if s.cfg.DedupWindowMinutes > 0 && validated.bizDedupHash != "" {
			since := time.Now().Add(-time.Duration(s.cfg.DedupWindowMinutes) * time.Minute)
			var dup model.WorkOrder
			err := tx.Where(
				"customer_id = ? AND scene_code = ? AND biz_dedup_hash = ? AND status IN ? AND created_at >= ?",
				actor.CustomerID,
				string(scene.Code),
				validated.bizDedupHash,
				[]string{string(StatusSubmitted), string(StatusProcessing)},
				since,
			).Order("id DESC").First(&dup).Error
			if err == nil {
				dupSt := StatusFromDB(dup.Status)
				result = &CreateResult{
					OK:        false,
					Status:    "DUPLICATE",
					ErrorCode: "DUPLICATE_ACTIVE_ORDER",
					Message:   fmt.Sprintf("您近期已提交过相同的%s申请（工单 #%d，当前状态：%s），无需重复创建。", scene.DisplayName, dup.ID, dupSt.DisplayName()),
					WorkOrder: toSummaryItem(&dup),
				}
				return nil
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}

		now := time.Now()
		payloadBytes, _ := json.Marshal(validated.normalizedPayload)
		attBytes, _ := json.Marshal(nonNilStrings(validated.attachmentIDs))
		diffBytes, _ := json.Marshal(validated.diffPayload)

		var srcMsg *string
		if strings.TrimSpace(actor.SourceMessageID) != "" {
			v := strings.TrimSpace(actor.SourceMessageID)
			srcMsg = &v
		}

		po := model.WorkOrder{
			TicketNo:              ids.NewTicketNo(),
			CustomerID:            actor.CustomerID,
			ConversationID:        actor.ConversationID,
			SessionID:             actor.SessionID,
			SourceMessageID:       srcMsg,
			Domain:                string(scene.Domain),
			SceneCode:             string(scene.Code),
			SceneName:             scene.DisplayName,
			TitleSummary:          clipRunes(validated.titleSummary, 200),
			ModuleName:            clipRunes(validated.moduleName, 64),
			Status:                string(StatusSubmitted),
			Progress:              "工单已提交，等待客服受理",
			Result:                "",
			PayloadJSON:           string(payloadBytes),
			AttachmentIDsJSON:     string(attBytes),
			IdempotencyKey:        idempotencyKey,
			BizDedupHash:          validated.bizDedupHash,
			UnreadCustomerUpdates: 0,
			Version:               0,
			CreatedAt:             now,
			UpdatedAt:             now,
		}
		if err := tx.Create(&po).Error; err != nil {
			return err
		}
		if err := insertEventTx(tx, po.ID, "CREATED", "CUSTOMER", actor.CustomerID, srcMsg, string(diffBytes), "客户提交工单", now); err != nil {
			return err
		}

		logger.L().Info("工单创建成功",
			zap.Int64("workOrderId", po.ID),
			zap.String("ticketNo", po.TicketNo),
			zap.String("sceneCode", po.SceneCode),
			zap.String("customerId", po.CustomerID),
		)
		result = &CreateResult{
			OK:        true,
			Status:    "CREATED",
			Message:   fmt.Sprintf("已成功创建%s（工单 #%d，单号 %s）", scene.DisplayName, po.ID, po.TicketNo),
			WorkOrder: toSummaryItem(&po),
		}
		return nil
	})

	if txErr != nil {
		// 并发命中唯一索引 idempotency_key 时幂等返回已存在工单
		var existed model.WorkOrder
		if findErr := s.db.WithContext(ctx).Where("idempotency_key = ?", idempotencyKey).First(&existed).Error; findErr == nil {
			return &CreateResult{
				OK:        true,
				Status:    "CREATED",
				Message:   fmt.Sprintf("工单 #%d（%s）已创建", existed.ID, existed.TicketNo),
				WorkOrder: toSummaryItem(&existed),
			}, nil
		}
		return nil, txErr
	}
	return result, nil
}

func (s *Service) doUpdateBugOrder(ctx context.Context, actor ActorContext, scene SceneMeta, workOrderID int64, incoming map[string]any) (*CreateResult, error) {
	var result *CreateResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked model.WorkOrder
		if err := lockForUpdate(tx).Where("id = ?", workOrderID).First(&locked).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				result = &CreateResult{
					OK:        false,
					Status:    "FORBIDDEN",
					ErrorCode: "FORBIDDEN_OR_NOT_FOUND",
					Field:     "work_order_id",
					Message:   "未找到属于当前用户的可更新 Bug 工单，请核实工单信息，不得新建替代更新。",
				}
				return nil
			}
			return err
		}
		if locked.CustomerID != actor.CustomerID || locked.SceneCode != string(scene.Code) {
			result = &CreateResult{
				OK:        false,
				Status:    "FORBIDDEN",
				ErrorCode: "FORBIDDEN_OR_NOT_FOUND",
				Field:     "work_order_id",
				Message:   "未找到属于当前用户的可更新 Bug 工单，请核实工单信息，不得新建替代更新。",
			}
			return nil
		}

		currentStatus := StatusFromDB(locked.Status)
		if !currentStatus.IsEditable() {
			result = &CreateResult{
				OK:        false,
				Status:    "CLOSED",
				ErrorCode: "ORDER_ALREADY_CLOSED",
				Message:   fmt.Sprintf("该工单当前状态为「%s」，不可修改或重开。", currentStatus.DisplayName()),
				WorkOrder: toSummaryItem(&locked),
			}
			return nil
		}

		existingPayload := parseJSONMap(locked.PayloadJSON)
		merged := validateAndMergeBugUpdate(ctx, tx, actor, incoming, existingPayload)
		if !merged.valid {
			firstField := ""
			if len(merged.invalidFields) > 0 {
				firstField = merged.invalidFields[0].Field
			}
			result = failedCreate(merged.errorCode, firstField, merged.message, merged.missingFields, merged.invalidFields)
			return nil
		}

		now := time.Now()
		payloadBytes, _ := json.Marshal(merged.normalizedPayload)
		attBytes, _ := json.Marshal(nonNilStrings(merged.attachmentIDs))
		diffBytes, _ := json.Marshal(merged.diffPayload)

		res := tx.Model(&model.WorkOrder{}).
			Where("id = ? AND version = ? AND status IN ?", workOrderID, locked.Version, []string{string(StatusSubmitted), string(StatusProcessing)}).
			Updates(map[string]any{
				"title_summary":           clipRunes(merged.titleSummary, 200),
				"module_name":             clipRunes(merged.moduleName, 64),
				"payload_json":            string(payloadBytes),
				"attachment_ids_json":     string(attBytes),
				"unread_customer_updates": gorm.Expr("unread_customer_updates + 1"),
				"version":                 locked.Version + 1,
				"updated_at":              now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			var latest model.WorkOrder
			_ = tx.Where("id = ?", workOrderID).First(&latest).Error
			latestSt := StatusFromDB(latest.Status)
			if latestSt.IsEditable() {
				result = failedCreate("CONCURRENT_MODIFICATION", "", fmt.Sprintf("工单刚刚被并发更新（当前状态：%s），请重试补充操作。", latestSt.DisplayName()), nil, nil)
			} else {
				result = &CreateResult{
					OK:        false,
					Status:    "CLOSED",
					ErrorCode: "ORDER_ALREADY_CLOSED",
					Message:   fmt.Sprintf("工单状态刚刚发生变化（当前：%s），本次更新未写入。", latestSt.DisplayName()),
					WorkOrder: toSummaryItem(&latest),
				}
			}
			return nil
		}

		var srcMsg *string
		if strings.TrimSpace(actor.SourceMessageID) != "" {
			v := strings.TrimSpace(actor.SourceMessageID)
			srcMsg = &v
		}
		if err := insertEventTx(tx, workOrderID, "UPDATED", "CUSTOMER", actor.CustomerID, srcMsg, string(diffBytes), "客户补充/修正 Bug 定位信息", now); err != nil {
			return err
		}

		locked.TitleSummary = clipRunes(merged.titleSummary, 200)
		locked.ModuleName = clipRunes(merged.moduleName, 64)
		locked.UpdatedAt = now
		result = &CreateResult{
			OK:        true,
			Status:    "UPDATED",
			Message:   fmt.Sprintf("工单 #%d 已补充更新", workOrderID),
			WorkOrder: toSummaryItem(&locked),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Cancel 执行客户主动取消工单规则：发票工单一旦提交禁止取消；Bug 工单仅 SUBMITTED/PROCESSING 可取消，CANCELLED 幂等返回。
func (s *Service) Cancel(ctx context.Context, actor ActorContext, sceneCodeOpt string, workOrderID int64, ticketNo, reason string) (*CancelResult, error) {
	if strings.TrimSpace(actor.CustomerID) == "" {
		return &CancelResult{OK: false, Status: "FORBIDDEN", ErrorCode: "UNAUTHORIZED", Message: "无法识别当前登录客户身份"}, nil
	}
	if strings.TrimSpace(sceneCodeOpt) != "" {
		scene, ok := ParseScene(sceneCodeOpt)
		if !ok || !scene.Cancellable {
			return &CancelResult{
				OK:        false,
				Status:    "VALIDATION_ERROR",
				ErrorCode: "CANCEL_NOT_SUPPORTED",
				Message:   "仅 bug.general 场景支持取消工单，发票工单提交后不支持取消",
			}, nil
		}
	}
	if workOrderID <= 0 && strings.TrimSpace(ticketNo) == "" {
		return &CancelResult{
			OK:        false,
			Status:    "VALIDATION_ERROR",
			ErrorCode: "INVALID_WORK_ORDER_ID",
			Message:   "必须提供有效的 work_order_id 或 ticket_no",
		}, nil
	}

	var result *CancelResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked model.WorkOrder
		q := lockForUpdate(tx)
		if workOrderID > 0 {
			q = q.Where("id = ?", workOrderID)
		} else {
			q = q.Where("ticket_no = ?", strings.TrimSpace(ticketNo))
		}
		if err := q.First(&locked).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				result = &CancelResult{
					OK:        false,
					Status:    "NOT_FOUND",
					ErrorCode: "FORBIDDEN_OR_NOT_FOUND",
					Message:   "未找到属于当前用户的工单。",
				}
				return nil
			}
			return err
		}
		if locked.CustomerID != actor.CustomerID {
			result = &CancelResult{
				OK:        false,
				Status:    "FORBIDDEN",
				ErrorCode: "FORBIDDEN_OR_NOT_FOUND",
				Message:   "无权操作非本人的工单。",
			}
			return nil
		}
		scene, ok := ParseScene(locked.SceneCode)
		if !ok || !scene.Cancellable {
			result = &CancelResult{
				OK:        false,
				Status:    "VALIDATION_ERROR",
				ErrorCode: "CANCEL_NOT_SUPPORTED",
				Message:   fmt.Sprintf("场景 %s 不支持用户取消工单，发票工单提交后不支持撤回。", locked.SceneCode),
				WorkOrder: toSummaryItem(&locked),
			}
			return nil
		}

		current := StatusFromDB(locked.Status)
		if current == StatusCancelled {
			result = &CancelResult{
				OK:        true,
				Status:    "CANCELLED",
				Message:   fmt.Sprintf("工单 #%d 已处于已取消状态", locked.ID),
				WorkOrder: toSummaryItem(&locked),
			}
			return nil
		}
		if current.IsTerminalClosed() {
			result = &CancelResult{
				OK:        false,
				Status:    "CLOSED",
				ErrorCode: "ORDER_ALREADY_CLOSED",
				Message:   fmt.Sprintf("该工单%s，无法取消。", current.DisplayName()),
				WorkOrder: toSummaryItem(&locked),
			}
			return nil
		}
		if !current.IsCancellable() {
			result = &CancelResult{
				OK:        false,
				Status:    "VALIDATION_ERROR",
				ErrorCode: "ORDER_NOT_CANCELLABLE",
				Message:   fmt.Sprintf("工单当前状态（%s）不支持取消。", current.DisplayName()),
				WorkOrder: toSummaryItem(&locked),
			}
			return nil
		}

		now := time.Now()
		res := tx.Model(&model.WorkOrder{}).
			Where("id = ? AND version = ? AND status IN ?", locked.ID, locked.Version, []string{string(StatusSubmitted), string(StatusProcessing)}).
			Updates(map[string]any{
				"status":        string(StatusCancelled),
				"cancel_reason": CancelReasonUser,
				"progress":      "用户已撤回反馈，工单已取消",
				"result":        "用户主动取消",
				"finished_at":   now,
				"version":       locked.Version + 1,
				"updated_at":    now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			var latest model.WorkOrder
			_ = tx.Where("id = ?", locked.ID).First(&latest).Error
			latestSt := StatusFromDB(latest.Status)
			if latestSt == StatusCancelled {
				result = &CancelResult{
					OK:        true,
					Status:    "CANCELLED",
					Message:   fmt.Sprintf("工单 #%d 已取消", latest.ID),
					WorkOrder: toSummaryItem(&latest),
				}
				return nil
			}
			if latestSt.IsTerminalClosed() {
				result = &CancelResult{
					OK:        false,
					Status:    "CLOSED",
					ErrorCode: "ORDER_ALREADY_CLOSED",
					Message:   fmt.Sprintf("工单状态已变更为%s，未能取消。", latestSt.DisplayName()),
					WorkOrder: toSummaryItem(&latest),
				}
				return nil
			}
			result = &CancelResult{
				OK:        false,
				Status:    "VALIDATION_ERROR",
				ErrorCode: "CONCURRENT_MODIFICATION",
				Message:   "工单状态刚刚并发更新，请重试取消。",
			}
			return nil
		}

		var srcMsg *string
		if strings.TrimSpace(actor.SourceMessageID) != "" {
			v := strings.TrimSpace(actor.SourceMessageID)
			srcMsg = &v
		}
		eventNote := "用户明确撤回 Bug 反馈"
		if trimmedReason := strings.TrimSpace(reason); trimmedReason != "" && trimmedReason != CancelReasonUser {
			eventNote = clipRunes("用户撤回 Bug 反馈："+trimmedReason, 1000)
		}
		if err := insertEventTx(tx, locked.ID, "CANCELLED", "CUSTOMER", actor.CustomerID, srcMsg, `{"reason":"user_cancelled"}`, eventNote, now); err != nil {
			return err
		}

		locked.Status = string(StatusCancelled)
		cr := CancelReasonUser
		locked.CancelReason = &cr
		locked.Progress = "用户已撤回反馈，工单已取消"
		locked.Result = "用户主动取消"
		locked.FinishedAt = &now
		locked.UpdatedAt = now
		result = &CancelResult{
			OK:        true,
			Status:    "CANCELLED",
			Message:   fmt.Sprintf("工单 #%d 已成功取消", locked.ID),
			WorkOrder: toSummaryItem(&locked),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// CancelForAgentRollback 供 agentgov 在任务失败/中断且未对用户展示时自动补偿撤回新建的 Bug 工单。
func (s *Service) CancelForAgentRollback(ctx context.Context, customerID string, workOrderID int64, taskID, note string) (*CancelResult, error) {
	if strings.TrimSpace(customerID) == "" {
		return &CancelResult{OK: false, Status: "FORBIDDEN", ErrorCode: "UNAUTHORIZED", Message: "无法识别工单所属客户"}, nil
	}
	if workOrderID <= 0 {
		return &CancelResult{OK: false, Status: "VALIDATION_ERROR", ErrorCode: "INVALID_WORK_ORDER_ID", Message: "work_order_id 必须为正整数"}, nil
	}

	var result *CancelResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked model.WorkOrder
		if err := lockForUpdate(tx).Where("id = ?", workOrderID).First(&locked).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				result = &CancelResult{OK: false, Status: "NOT_FOUND", ErrorCode: "FORBIDDEN_OR_NOT_FOUND", Message: "未找到属于该客户的 Bug 工单"}
				return nil
			}
			return err
		}
		if locked.CustomerID != customerID || locked.SceneCode != string(SceneBugGeneral) {
			result = &CancelResult{OK: false, Status: "FORBIDDEN", ErrorCode: "FORBIDDEN_OR_NOT_FOUND", Message: "未找到属于该客户的 Bug 工单"}
			return nil
		}

		current := StatusFromDB(locked.Status)
		if current == StatusCancelled {
			result = &CancelResult{OK: true, Status: "CANCELLED", Message: "工单已取消", WorkOrder: toSummaryItem(&locked)}
			return nil
		}
		if current.IsTerminalClosed() {
			result = &CancelResult{
				OK:        false,
				Status:    "CLOSED",
				ErrorCode: "ORDER_ALREADY_CLOSED",
				Message:   fmt.Sprintf("该工单%s，不能自动回滚。", current.DisplayName()),
				WorkOrder: toSummaryItem(&locked),
			}
			return nil
		}
		if !current.IsCancellable() {
			result = &CancelResult{
				OK:        false,
				Status:    "VALIDATION_ERROR",
				ErrorCode: "ORDER_NOT_CANCELLABLE",
				Message:   "当前工单状态不支持回滚取消",
			}
			return nil
		}

		now := time.Now()
		res := tx.Model(&model.WorkOrder{}).
			Where("id = ? AND version = ? AND status IN ?", workOrderID, locked.Version, []string{string(StatusSubmitted), string(StatusProcessing)}).
			Updates(map[string]any{
				"status":        string(StatusCancelled),
				"cancel_reason": CancelReasonAgentRollback,
				"progress":      "Agent 回退：工单已自动取消",
				"result":        "agent rollback",
				"finished_at":   now,
				"version":       locked.Version + 1,
				"updated_at":    now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			var latest model.WorkOrder
			_ = tx.Where("id = ?", workOrderID).First(&latest).Error
			latestSt := StatusFromDB(latest.Status)
			if latestSt == StatusCancelled {
				result = &CancelResult{OK: true, Status: "CANCELLED", Message: "工单已取消", WorkOrder: toSummaryItem(&latest)}
				return nil
			}
			if latestSt.IsTerminalClosed() {
				result = &CancelResult{OK: false, Status: "CLOSED", ErrorCode: "ORDER_ALREADY_CLOSED", Message: "工单已终态，未能回滚", WorkOrder: toSummaryItem(&latest)}
				return nil
			}
			result = &CancelResult{OK: false, Status: "VALIDATION_ERROR", ErrorCode: "CONCURRENT_MODIFICATION", Message: "并发修改，请稍后重试回滚"}
			return nil
		}

		baseNote := strings.TrimSpace(note)
		if baseNote == "" {
			baseNote = "Agent 回滚自动取消"
		}
		eventNote := clipRunes(fmt.Sprintf("%s taskId=%s", baseNote, strings.TrimSpace(taskID)), 1000)
		if err := insertEventTx(tx, workOrderID, "CANCELLED", "SYSTEM", CancelActorAgentRollback, nil, `{"reason":"agent_rollback"}`, eventNote, now); err != nil {
			return err
		}

		locked.Status = string(StatusCancelled)
		cr := CancelReasonAgentRollback
		locked.CancelReason = &cr
		locked.Progress = "Agent 回退：工单已自动取消"
		locked.Result = "agent rollback"
		locked.FinishedAt = &now
		locked.UpdatedAt = now
		logger.L().Info("Agent 自动补偿回滚取消工单成功",
			zap.Int64("workOrderId", workOrderID),
			zap.String("customerId", customerID),
			zap.String("taskId", taskID),
		)
		result = &CancelResult{
			OK:        true,
			Status:    "CANCELLED",
			Message:   "Agent 回退已自动取消孤儿 Bug 工单",
			WorkOrder: toSummaryItem(&locked),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// QueryCustomerOrders 供客户或 Agent 工具按条件查询本人近期脱敏工单状态。
func (s *Service) QueryCustomerOrders(ctx context.Context, customerID, domainRaw, sceneCodeRaw, statusRaw string, workOrderID int64, ticketNo string, limit int) ([]SummaryItem, error) {
	if strings.TrimSpace(customerID) == "" {
		return nil, errcode.Unauthorized("无法识别当前登录客户身份")
	}
	q := s.db.WithContext(ctx).Model(&model.WorkOrder{}).Where("customer_id = ?", customerID)

	if trimmed := strings.TrimSpace(domainRaw); trimmed != "" && !strings.EqualFold(trimmed, "all") {
		dom, ok := ParseDomain(trimmed)
		if !ok {
			return nil, errcode.IllegalParam("不支持的工单域：" + trimmed)
		}
		q = q.Where("domain = ?", string(dom))
	}
	if trimmed := strings.TrimSpace(sceneCodeRaw); trimmed != "" && !strings.EqualFold(trimmed, "all") {
		scene, ok := ParseScene(trimmed)
		if !ok {
			return nil, errcode.IllegalParam("不支持的工单场景编码：" + trimmed)
		}
		q = q.Where("scene_code = ?", string(scene.Code))
	}
	if trimmed := strings.TrimSpace(statusRaw); trimmed != "" && !strings.EqualFold(trimmed, "all") {
		st, ok := ParseStatusFilter(trimmed)
		if !ok {
			return nil, errcode.IllegalParam("不支持的工单状态：" + trimmed)
		}
		q = q.Where("status = ?", string(st))
	}
	if workOrderID > 0 {
		q = q.Where("id = ?", workOrderID)
	}
	if trimmed := strings.TrimSpace(ticketNo); trimmed != "" {
		q = q.Where("ticket_no = ?", trimmed)
	}

	maxLimit := s.cfg.StatusQueryLimit
	if maxLimit <= 0 {
		maxLimit = 5
	}
	if limit <= 0 || limit > 20 {
		limit = maxLimit
	}

	var rows []model.WorkOrder
	if err := q.Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]SummaryItem, 0, len(rows))
	for i := range rows {
		items = append(items, *toSummaryItem(&rows[i]))
	}
	return items, nil
}

// FindForReconcileByKey 供 agentgov 按幂等键或 (customer_id, source_message_id, scene_code) 对账建单结果。
func (s *Service) FindForReconcileByKey(ctx context.Context, idempotencyKey, customerID, sourceMessageID, sceneCode string) (*ReconcileView, error) {
	if strings.TrimSpace(idempotencyKey) != "" {
		var po model.WorkOrder
		if err := s.db.WithContext(ctx).Where("idempotency_key = ?", strings.TrimSpace(idempotencyKey)).First(&po).Error; err == nil {
			return toReconcileView(&po), nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	if customerID == "" || sourceMessageID == "" || sceneCode == "" {
		return nil, nil
	}
	normScene := sceneCode
	if meta, ok := ParseScene(sceneCode); ok {
		normScene = string(meta.Code)
	}
	var po model.WorkOrder
	err := s.db.WithContext(ctx).
		Where("customer_id = ? AND source_message_id = ? AND scene_code = ?", customerID, sourceMessageID, normScene).
		Order("id DESC").
		First(&po).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return toReconcileView(&po), nil
}

// FindForReconcileByID 供 agentgov 按工单主键与客户归属对账更新或取消结果。
func (s *Service) FindForReconcileByID(ctx context.Context, customerID string, workOrderID int64) (*ReconcileView, error) {
	if strings.TrimSpace(customerID) == "" || workOrderID <= 0 {
		return nil, nil
	}
	var po model.WorkOrder
	err := s.db.WithContext(ctx).Where("id = ? AND customer_id = ?", workOrderID, customerID).First(&po).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return toReconcileView(&po), nil
}

// ListAdminOrders 对应 GET /api/admin/tickets 分页查询与状态聚合。
func (s *Service) ListAdminOrders(ctx context.Context, domainRaw, sceneCodeRaw, statusRaw, keyword string, page, pageSize int) (*AdminWorkOrderPageResponse, error) {
	var domainFilter string
	if strings.TrimSpace(domainRaw) != "" {
		dom, ok := ParseDomain(domainRaw)
		if !ok {
			return nil, errcode.IllegalParam("不支持的工单域筛选值：" + strings.TrimSpace(domainRaw))
		}
		domainFilter = string(dom)
	}
	var sceneFilter string
	if strings.TrimSpace(sceneCodeRaw) != "" {
		scene, ok := ParseScene(sceneCodeRaw)
		if !ok {
			return nil, errcode.IllegalParam("不支持的工单场景筛选值：" + strings.TrimSpace(sceneCodeRaw))
		}
		sceneFilter = string(scene.Code)
	}
	var statusFilter string
	if strings.TrimSpace(statusRaw) != "" {
		st, ok := ParseStatusFilter(statusRaw)
		if !ok {
			return nil, errcode.IllegalParam("不支持的工单状态筛选值：" + strings.TrimSpace(statusRaw))
		}
		statusFilter = string(st)
	}

	safePage := page
	if safePage < 1 {
		safePage = 1
	} else if safePage > 100000 {
		safePage = 100000
	}
	safeSize := pageSize
	if safeSize < 1 {
		safeSize = 15
	} else if safeSize > 100 {
		safeSize = 100
	}
	offset := (safePage - 1) * safeSize

	q := s.db.WithContext(ctx).Model(&model.WorkOrder{})
	if domainFilter != "" {
		q = q.Where("domain = ?", domainFilter)
	}
	if sceneFilter != "" {
		q = q.Where("scene_code = ?", sceneFilter)
	}
	if statusFilter != "" {
		q = q.Where("status = ?", statusFilter)
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(ticket_no LIKE ? OR customer_id LIKE ? OR title_summary LIKE ? OR module_name LIKE ?)", like, like, like, like)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}

	var rows []model.WorkOrder
	if total > 0 {
		if err := q.Order("updated_at DESC, id DESC").Offset(offset).Limit(safeSize).Find(&rows).Error; err != nil {
			return nil, err
		}
	}

	statusCounts := map[string]int64{
		string(StatusSubmitted):  0,
		string(StatusProcessing): 0,
		string(StatusCompleted):  0,
		string(StatusClosed):     0,
		string(StatusCancelled):  0,
	}
	type statusCountRow struct {
		Status string `gorm:"column:status"`
		Cnt    int64  `gorm:"column:cnt"`
	}
	var cntRows []statusCountRow
	cntQuery := s.db.WithContext(ctx).Model(&model.WorkOrder{}).Select("status, COUNT(*) AS cnt")
	if domainFilter != "" {
		cntQuery = cntQuery.Where("domain = ?", domainFilter)
	}
	if err := cntQuery.Group("status").Scan(&cntRows).Error; err != nil {
		return nil, err
	}
	for _, r := range cntRows {
		if _, exists := statusCounts[r.Status]; exists {
			statusCounts[r.Status] = r.Cnt
		}
	}

	items := make([]AdminWorkOrderPageItem, 0, len(rows))
	for _, po := range rows {
		st := StatusFromDB(po.Status)
		items = append(items, AdminWorkOrderPageItem{
			WorkOrderID:           po.ID,
			TicketNo:              po.TicketNo,
			CustomerID:            po.CustomerID,
			ConversationID:        po.ConversationID,
			Domain:                po.Domain,
			SceneCode:             po.SceneCode,
			SceneName:             po.SceneName,
			TitleSummary:          po.TitleSummary,
			ModuleName:            po.ModuleName,
			Status:                string(st),
			StatusName:            st.DisplayName(),
			Progress:              po.Progress,
			AssignedStaffID:       po.AssignedStaffID,
			UnreadCustomerUpdates: po.UnreadCustomerUpdates,
			CreatedAt:             po.CreatedAt,
			UpdatedAt:             po.UpdatedAt,
			FinishedAt:            po.FinishedAt,
		})
	}

	return &AdminWorkOrderPageResponse{
		Items:        items,
		Total:        total,
		Page:         safePage,
		PageSize:     safeSize,
		StatusCounts: statusCounts,
	}, nil
}

// GetAdminOrderDetail 对应 GET /api/admin/tickets/:workOrderId 查看详情并清零客户未读更新数。
func (s *Service) GetAdminOrderDetail(ctx context.Context, workOrderID int64, staffID string) (*AdminWorkOrderDetailResponse, error) {
	if strings.TrimSpace(staffID) == "" {
		return nil, errcode.Unauthorized("无法识别坐席身份")
	}
	if workOrderID <= 0 {
		return nil, errcode.IllegalParam("工单 ID 不合法")
	}
	var po model.WorkOrder
	if err := s.db.WithContext(ctx).Where("id = ?", workOrderID).First(&po).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("工单不存在")
		}
		return nil, err
	}
	if po.UnreadCustomerUpdates > 0 {
		_ = s.db.WithContext(ctx).Model(&model.WorkOrder{}).
			Where("id = ?", workOrderID).
			Update("unread_customer_updates", 0).Error
		po.UnreadCustomerUpdates = 0
	}
	return s.toAdminDetail(ctx, &po)
}

// HandleAdminOrder 对应 POST /api/admin/tickets/:workOrderId/handle 坐席处理流转（ACCEPT / UPDATE_PROGRESS / COMPLETE / CLOSE / ADD_NOTE）。
func (s *Service) HandleAdminOrder(ctx context.Context, workOrderID int64, staffID string, req AdminWorkOrderHandleRequest) (*AdminWorkOrderDetailResponse, error) {
	staffID = strings.TrimSpace(staffID)
	if staffID == "" {
		return nil, errcode.Unauthorized("无法识别坐席身份")
	}
	if workOrderID <= 0 {
		return nil, errcode.IllegalParam("工单 ID 不合法")
	}
	action := strings.ToUpper(strings.TrimSpace(req.Action))
	if action == "" {
		return nil, errcode.IllegalParam("处理动作不能为空")
	}
	progress := strings.TrimSpace(req.Progress)
	resultText := strings.TrimSpace(req.Result)
	note := strings.TrimSpace(req.Note)

	var updatedPO model.WorkOrder
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked model.WorkOrder
		if err := lockForUpdate(tx).Where("id = ?", workOrderID).First(&locked).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errcode.IllegalParam("工单不存在")
			}
			return err
		}

		current := StatusFromDB(locked.Status)
		now := time.Now()

		if action == "ADD_NOTE" {
			if note == "" {
				return errcode.IllegalParam("处理备注不能为空")
			}
			if err := insertEventTx(tx, workOrderID, "STAFF_NOTE", "STAFF", staffID, nil, "", clipRunes(note, 1000), now); err != nil {
				return err
			}
			if locked.UnreadCustomerUpdates > 0 {
				if err := tx.Model(&model.WorkOrder{}).Where("id = ?", workOrderID).Update("unread_customer_updates", 0).Error; err != nil {
					return err
				}
				locked.UnreadCustomerUpdates = 0
			}
			updatedPO = locked
			return nil
		}

		if current == StatusCancelled {
			return errcode.IllegalParam("该工单已被客户取消，无法继续受理或结案")
		}
		if current == StatusClosed {
			return errcode.IllegalParam("该工单已关闭归档，无法修改状态")
		}

		prevProgress := strings.TrimSpace(locked.Progress)
		prevResult := strings.TrimSpace(locked.Result)
		progressChanged := progress != "" && progress != prevProgress
		resultChanged := resultText != "" && resultText != prevResult

		var nextStatus Status
		nextProgress := prevProgress
		if progress != "" {
			nextProgress = clipRunes(progress, 512)
		}
		nextResult := prevResult
		if resultText != "" {
			nextResult = clipRunes(resultText, 1000)
		}
		nextFinishedAt := locked.FinishedAt
		assignedStaff := staffID
		if locked.AssignedStaffID != nil && strings.TrimSpace(*locked.AssignedStaffID) != "" {
			assignedStaff = strings.TrimSpace(*locked.AssignedStaffID)
		}

		switch action {
		case "ACCEPT":
			if current != StatusSubmitted {
				return errcode.IllegalParam("仅已提交状态的工单可执行受理操作")
			}
			nextStatus = StatusProcessing
			assignedStaff = staffID
			if !progressChanged {
				nextProgress = "客服已受理，正在处理"
			}
		case "UPDATE_PROGRESS":
			if current != StatusSubmitted && current != StatusProcessing {
				return errcode.IllegalParam("当前状态不允许更新处理进度")
			}
			if progress == "" {
				return errcode.IllegalParam("请填写最新处理进度说明")
			}
			nextStatus = StatusProcessing
		case "COMPLETE":
			if current != StatusSubmitted && current != StatusProcessing {
				return errcode.IllegalParam("当前状态不允许执行处理完成")
			}
			if resultText == "" {
				return errcode.IllegalParam("请填写处理结果说明")
			}
			nextStatus = StatusCompleted
			if !progressChanged {
				nextProgress = "工单已处理完成"
			}
			t := now
			nextFinishedAt = &t
		case "CLOSE":
			nextStatus = StatusClosed
			if !progressChanged {
				nextProgress = "工单已结案关闭"
			}
			if nextFinishedAt == nil {
				t := now
				nextFinishedAt = &t
			}
		default:
			return errcode.IllegalParam("不支持的处理动作：" + action)
		}

		res := tx.Model(&model.WorkOrder{}).
			Where("id = ? AND version = ?", workOrderID, locked.Version).
			Updates(map[string]any{
				"status":                  string(nextStatus),
				"assigned_staff_id":       assignedStaff,
				"progress":                nextProgress,
				"result":                  nextResult,
				"finished_at":             nextFinishedAt,
				"unread_customer_updates": 0,
				"version":                 locked.Version + 1,
				"updated_at":              now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errcode.IllegalParam("工单状态已并发变更，请刷新后重试")
		}

		diff := map[string]any{
			"action":     action,
			"fromStatus": string(current),
			"toStatus":   string(nextStatus),
		}
		if nextProgress != prevProgress {
			diff["progress"] = nextProgress
		}
		if resultChanged {
			diff["result"] = nextResult
		}
		diffBytes, _ := json.Marshal(diff)
		eventNote := note
		if eventNote == "" {
			eventNote = "状态更新为：" + nextStatus.DisplayName()
		}
		if err := insertEventTx(tx, workOrderID, "STATUS_CHANGED", "STAFF", staffID, nil, string(diffBytes), clipRunes(eventNote, 1000), now); err != nil {
			return err
		}

		if err := tx.Where("id = ?", workOrderID).First(&updatedPO).Error; err != nil {
			return err
		}
		logger.L().Info("后台坐席处理工单完成",
			zap.Int64("workOrderId", workOrderID),
			zap.String("staffId", staffID),
			zap.String("action", action),
			zap.String("toStatus", string(nextStatus)),
		)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.toAdminDetail(ctx, &updatedPO)
}

func (s *Service) toAdminDetail(ctx context.Context, po *model.WorkOrder) (*AdminWorkOrderDetailResponse, error) {
	st := StatusFromDB(po.Status)
	payloadMap := parseJSONMap(po.PayloadJSON)
	attIDs := parseJSONStringList(po.AttachmentIDsJSON)

	attachments := make([]AdminAttachmentItem, 0, len(attIDs))
	if len(attIDs) > 0 {
		var attRows []model.IMAttachment
		if err := s.db.WithContext(ctx).Where("attachment_id IN ?", attIDs).Find(&attRows).Error; err != nil {
			return nil, err
		}
		byID := make(map[string]model.IMAttachment, len(attRows))
		for _, r := range attRows {
			byID[r.AttachmentID] = r
		}
		for _, id := range attIDs {
			if r, ok := byID[id]; ok && r.State == "READY" {
				attachments = append(attachments, AdminAttachmentItem{
					AttachmentID: r.AttachmentID,
					Name:         r.Name,
					Mime:         r.Mime,
					Size:         r.Size,
					PreviewURL:   s.kodoSigner.PrivateDownloadURL(r.ObjectKey, 15*time.Minute),
				})
			}
		}
	}

	var evRows []model.WorkOrderEvent
	if err := s.db.WithContext(ctx).Where("work_order_id = ?", po.ID).Order("id ASC").Find(&evRows).Error; err != nil {
		return nil, err
	}
	events := make([]AdminEventItem, 0, len(evRows))
	for _, ev := range evRows {
		events = append(events, AdminEventItem{
			EventID:         ev.EventID,
			EventType:       ev.EventType,
			ActorType:       ev.ActorType,
			ActorID:         ev.ActorID,
			SourceMessageID: ev.SourceMessageID,
			DiffJSON:        ev.DiffJSON,
			Note:            ev.Note,
			CreatedAt:       ev.CreatedAt,
		})
	}

	return &AdminWorkOrderDetailResponse{
		WorkOrderID:           po.ID,
		TicketNo:              po.TicketNo,
		CustomerID:            po.CustomerID,
		ConversationID:        po.ConversationID,
		SessionID:             po.SessionID,
		SourceMessageID:       po.SourceMessageID,
		Domain:                po.Domain,
		SceneCode:             po.SceneCode,
		SceneName:             po.SceneName,
		TitleSummary:          po.TitleSummary,
		ModuleName:            po.ModuleName,
		Status:                string(st),
		StatusName:            st.DisplayName(),
		Progress:              po.Progress,
		Result:                po.Result,
		Payload:               payloadMap,
		Attachments:           attachments,
		AssignedStaffID:       po.AssignedStaffID,
		CancelReason:          po.CancelReason,
		UnreadCustomerUpdates: po.UnreadCustomerUpdates,
		CreatedAt:             po.CreatedAt,
		UpdatedAt:             po.UpdatedAt,
		FinishedAt:            po.FinishedAt,
		Events:                events,
	}, nil
}

func insertEventTx(tx *gorm.DB, workOrderID int64, eventType, actorType, actorID string, srcMsg *string, diffJSON, note string, now time.Time) error {
	ev := model.WorkOrderEvent{
		EventID:         ids.NewID(),
		WorkOrderID:     workOrderID,
		EventType:       eventType,
		ActorType:       actorType,
		ActorID:         actorID,
		SourceMessageID: srcMsg,
		DiffJSON:        diffJSON,
		Note:            note,
		CreatedAt:       now,
	}
	return tx.Create(&ev).Error
}

func lockForUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Dialector != nil && tx.Dialector.Name() == "sqlite" {
		return tx
	}
	return tx.Clauses(clause.Locking{Strength: "UPDATE"})
}

func buildIdempotencyKey(actor ActorContext, scene SceneCode) string {
	gen := strings.TrimSpace(actor.GenerationID)
	if gen == "" {
		gen = ids.NewID()
	}
	return clipRunes(gen+":"+string(scene), 96)
}

func toSummaryItem(po *model.WorkOrder) *SummaryItem {
	if po == nil {
		return nil
	}
	st := StatusFromDB(po.Status)
	finishedAt := ""
	if po.FinishedAt != nil {
		finishedAt = po.FinishedAt.Format(timeLayout)
	}
	return &SummaryItem{
		WorkOrderID:  po.ID,
		TicketNo:     po.TicketNo,
		Domain:       po.Domain,
		SceneCode:    po.SceneCode,
		SceneName:    po.SceneName,
		TitleSummary: po.TitleSummary,
		ModuleName:   po.ModuleName,
		Status:       st.ProtocolCode(),
		StatusName:   st.DisplayName(),
		Progress:     po.Progress,
		Result:       po.Result,
		CreatedAt:    po.CreatedAt.Format(timeLayout),
		UpdatedAt:    po.UpdatedAt.Format(timeLayout),
		FinishedAt:   finishedAt,
	}
}

func toReconcileView(po *model.WorkOrder) *ReconcileView {
	return &ReconcileView{
		WorkOrderID:  po.ID,
		TicketNo:     po.TicketNo,
		SceneCode:    po.SceneCode,
		Status:       po.Status,
		TitleSummary: po.TitleSummary,
	}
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

func parseJSONMap(raw string) map[string]any {
	out := make(map[string]any)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil || out == nil {
		return make(map[string]any)
	}
	return out
}

func parseJSONStringList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return []string{}
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
