package im

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
)

// FeedbackMessage 客户对普通 AI 回复评价（UP/DOWN），仅保留首次选择并同步 EvalTraceRecorder。
func (s *ChatService) FeedbackMessage(ctx context.Context, customerID, conversationID, messageID, value string) (string, error) {
	if err := s.CheckReadable(ctx, port.ActorCustomer, customerID, conversationID); err != nil {
		return "", err
	}
	value = strings.TrimSpace(value)
	if value != "UP" && value != "DOWN" {
		return "", errcode.IllegalParam("评价只能选择 UP 或 DOWN")
	}

	var saved string
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var msg model.IMMessage
		if err := LockForUpdate(tx).Where("message_id = ?", messageID).First(&msg).Error; err != nil {
			return missingAs(err, errcode.IllegalParam("只能评价本会话的智能助手消息"))
		}
		if msg.ConversationID != conversationID || msg.SenderType != SenderAI {
			return errcode.IllegalParam("只能评价本会话的智能助手消息")
		}
		if msg.MessageType == MsgTypeWelcome || msg.MessageType == MsgTypeCard {
			return errcode.IllegalParam("欢迎语和卡片消息不支持评价")
		}
		if FAQIDFromContentJSON(msg.ContentJSON) != "" {
			return errcode.IllegalParam("FAQ 回复请使用原有评价入口")
		}

		var err error
		saved, err = saveFeedback(tx, msg, value, false)
		return err
	})
	if err != nil {
		return "", err
	}
	if rec := s.deps().evalRecorder; rec != nil {
		reportFailure("update IM feedback trace", rec.UpdateFeedbackByAIMessage(ctx, messageID, saved))
	}
	return saved, nil
}

// 保留未知字段和完整整数精度（特别是工单 ID），兼容旧版纯文本。
func saveFeedback(db *gorm.DB, msg model.IMMessage, value string, overwrite bool) (string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(msg.ContentJSON), &obj); err != nil || obj == nil {
		text, _ := json.Marshal(msg.ContentJSON)
		obj = map[string]json.RawMessage{"text": text}
	}
	var current string
	if !overwrite && json.Unmarshal(obj["feedback"], &current) == nil && (current == "UP" || current == "DOWN") {
		return current, nil
	}
	obj["feedback"], _ = json.Marshal(value)
	raw, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	return value, db.Model(&msg).Update("content_json", string(raw)).Error
}

// FeedbackFAQ 客户对关联 FAQ 的 AI 回复评价（支持重复提交覆盖）并同步 EvalTraceRecorder。
func (s *ChatService) FeedbackFAQ(ctx context.Context, customerID, messageID string, helpful bool) error {
	if !IsValidID(customerID) {
		return errcode.IllegalParam("客户不存在")
	}
	if !IsValidID(messageID) {
		return errcode.IllegalParam("消息不存在")
	}

	var msg model.IMMessage
	if err := s.db.WithContext(ctx).Where("message_id = ?", messageID).First(&msg).Error; err != nil {
		return missingAs(err, errcode.IllegalParam("消息不存在"))
	}
	if msg.SenderType != SenderAI {
		return errcode.IllegalParam("只能评价智能客服的回复")
	}
	if err := s.CheckReadable(ctx, port.ActorCustomer, customerID, msg.ConversationID); err != nil {
		return err
	}
	faqID := FAQIDFromContentJSON(msg.ContentJSON)
	if faqID == "" {
		return errcode.IllegalParam("这条回复没有关联问题")
	}

	choice := "DOWN"
	var helpfulInt int8
	if helpful {
		choice = "UP"
		helpfulInt = 1
	}

	ports := s.deps()
	if ports.faqPort != nil {
		if err := ports.faqPort.RecordFeedback(ctx, customerID, messageID, faqID, helpful); err != nil {
			return err
		}
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked model.IMMessage
		if err := LockForUpdate(tx).Where("id = ?", msg.ID).Take(&locked).Error; err != nil {
			return err
		}
		if ports.faqPort == nil {
			var feedback model.FAQFeedback
			err := tx.Where("message_id = ? AND customer_id = ?", messageID, customerID).Take(&feedback).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				err = tx.Create(&model.FAQFeedback{
					FeedbackID: ids.NewID(), FAQID: faqID, MessageID: messageID, CustomerID: customerID, Helpful: helpfulInt, CreatedAt: time.Now(),
				}).Error
			} else if err == nil {
				err = tx.Model(&feedback).Update("helpful", helpfulInt).Error
			}
			if err != nil {
				return err
			}
		}
		_, err := saveFeedback(tx, locked, choice, true)
		return err
	})
	if err != nil {
		return err
	}
	if rec := ports.evalRecorder; rec != nil {
		reportFailure("update FAQ feedback trace", rec.UpdateFeedbackByAIMessage(ctx, messageID, choice))
	}
	return nil
}
