package im

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

// seq 只在持有大会话行锁的事务内分配。消息、事件和 next_seq 任一步失败都回滚。
func (t *conversationTx) appendMessage(sess *model.IMSession, msg model.IMMessage, body ContentPayloadOptions, audience string) (*ws.MessageWire, error) {
	msg.MessageID = ids.NewID()
	msg.ConversationID = t.conv.ConversationID
	msg.SessionID = sess.SessionID
	msg.Seq = t.conv.NextSeq
	msg.ContentJSON = EncodeContentJSON(body)
	msg.CreatedAt = time.Now()
	if err := t.db.Create(&msg).Error; err != nil {
		// 生产库可能未开启全局 TranslateError，局部识别唯一键冲突。
		if translator, ok := t.db.Dialector.(gorm.ErrorTranslator); ok {
			err = translator.Translate(err)
		}
		return nil, fmt.Errorf("insert IM message: %w", err)
	}
	t.conv.NextSeq++
	t.touch(sess, msg.CreatedAt)
	wire := ParseMessageWire(msg)
	if err := t.emit(ws.BuildMessageCreated(wire), audience, staffIDOf(sess), "", &msg.Seq); err != nil {
		return nil, err
	}
	return &wire, nil
}

func validateMessageIDs(conversationID, clientMsgID string) error {
	if !IsValidID(conversationID) {
		return errcode.IllegalParam("会话不存在")
	}
	if !IsValidClientMsgID(clientMsgID) {
		return errcode.IllegalParam("消息编号不合法")
	}
	return nil
}

func existingMessage(db *gorm.DB, actorType, actorID, conversationID, clientMsgID string) (*ws.MessageWire, error) {
	var row model.IMMessage
	// 首次发送是常态，查无记录不触发 GORM 的记录缺失日志。
	result := db.Where("sender_type = ? AND sender_id = ? AND client_msg_id = ?", actorType, actorID, clientMsgID).
		Limit(1).Find(&row)
	switch {
	case result.Error != nil:
		return nil, fmt.Errorf("check IM client message: %w", result.Error)
	case result.RowsAffected == 0:
		return nil, nil
	case row.ConversationID != conversationID:
		return nil, errcode.IllegalParam("消息编号已被使用")
	}
	wire := ParseMessageWire(row)
	return &wire, nil
}

var errNeedAgentTTL = errors.New("IM agent session TTL required")

// 普通发送和 FAQ 共用鉴权、去重与小会话选择。重放不会创建会话或触发新的 AI 轮次。
func (s *ChatService) submit(ctx context.Context, actorType, actorID, conversationID, clientMsgID string,
	write func(*conversationTx, *model.IMSession) (*ws.MessageWire, error)) (*ws.MessageWire, error) {
	var out *ws.MessageWire
	var ttl time.Duration
	run := func(t *conversationTx) error {
		switch actorType {
		case port.ActorCustomer:
			if t.conv.CustomerID != actorID {
				return errcode.Forbidden("没有会话权限")
			}
		case port.ActorStaff:
			if err := t.requireServing(actorID); err != nil {
				return err
			}
		default:
			return errcode.Forbidden("身份不合法")
		}
		existing, err := existingMessage(t.db, actorType, actorID, conversationID, clientMsgID)
		if err != nil || existing != nil {
			out = existing
			return err
		}
		active := t.active()
		if active == nil {
			if ttl == 0 {
				return errNeedAgentTTL
			}
			active, err = t.createSession(KindAgent, ModeAIAgent, ttl)
			if err != nil {
				return err
			}
		}
		out, err = write(t, active)
		return err
	}
	err := s.transact(ctx, conversationID, run)
	if errors.Is(err, errNeedAgentTTL) {
		// 仅在过期后首次发消息时读配置。释放行锁后取值，再重新校验权限、幂等及会话状态。
		ttl = s.dialogTTL(ctx, KindAgent)
		err = s.transact(ctx, conversationID, run)
	}
	// 同一坐席可能在不同大会话同时使用一个幂等号，行锁无法覆盖此竞争。
	// 仅在唯一键冲突回滚后回读，权限和其他写入错误不得被旧消息掩盖。
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		existing, lookupErr := existingMessage(s.db.WithContext(ctx), actorType, actorID, conversationID, clientMsgID)
		if existing != nil || lookupErr != nil {
			return existing, lookupErr
		}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SendMessage 落库客户或坐席消息（支持 client_msg_id 幂等去重与图片/视频附件绑定），AI 模式下触发 ai.reply.requested。
func (s *ChatService) SendMessage(
	ctx context.Context,
	actorType, actorID, conversationID, clientMsgID, content string,
	attachmentIDs []string,
) (*ws.MessageWire, error) {
	conversationID = strings.TrimSpace(conversationID)
	clientMsgID = strings.TrimSpace(clientMsgID)

	if err := validateMessageIDs(conversationID, clientMsgID); err != nil {
		return nil, err
	}
	text := strings.TrimSpace(content)
	if len(attachmentIDs) == 0 || text != "" {
		if _, err := RequireText(text, s.messageMaxLength()); err != nil {
			return nil, err
		}
	}
	return s.submit(ctx, actorType, actorID, conversationID, clientMsgID, func(t *conversationTx, sess *model.IMSession) (*ws.MessageWire, error) {
		attachments, msgType, url, err := s.prepareAttachmentsTx(t.db, actorType, actorID, conversationID, attachmentIDs)
		if err != nil {
			return nil, err
		}
		msg := model.IMMessage{SenderType: actorType, SenderID: actorID, ClientMsgID: &clientMsgID, MessageType: msgType, URL: url}
		wire, err := t.appendMessage(sess, msg, ContentPayloadOptions{Text: text, Attachments: attachments}, audienceForSession(sess))
		if err != nil {
			return nil, err
		}
		if err := bindAttachments(t.db, attachmentIDs, wire.MessageID); err != nil {
			return nil, err
		}

		if actorType == port.ActorCustomer && sess.SessionKind == KindAgent && sess.Mode == ModeAIAgent {
			generationID := ids.NewID()
			sess.CurrentGenerationID = &generationID
			wire.TurnGenerationID = &generationID
			err = t.emit(ws.BuildAIReplyRequested(conversationID, wire.MessageID, generationID), ws.AudienceCustomer, "", "", nil)
		}
		return wire, err
	})
}

func audienceForSession(sess *model.IMSession) string {
	if sess.Mode == ModeHumanAgent {
		return ws.AudienceCustomerAssigned
	}
	if sess.Mode == ModeQueueing {
		return ws.AudienceCustomerAllStaff
	}
	return ws.AudienceCustomer
}
