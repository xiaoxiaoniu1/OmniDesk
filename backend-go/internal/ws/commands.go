package ws

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
)

var commandIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type inboundCommand struct {
	Type           string          `json:"type"`
	RequestID      string          `json:"request_id"`
	ConversationID string          `json:"conversation_id"`
	Payload        json.RawMessage `json:"payload"`
}

func (c *Connection) handleCommand(raw []byte) {
	ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
	defer cancel()

	var cmd inboundCommand
	if err := json.Unmarshal(raw, &cmd); err != nil {
		c.send(BuildError("", "", errcode.CodeIllegalParameter, "消息格式不正确").Marshal())
		return
	}

	reqID := strings.TrimSpace(cmd.RequestID)
	convID := strings.TrimSpace(cmd.ConversationID)
	if !commandIDPattern.MatchString(reqID) {
		c.send(BuildError(reqID, convID, errcode.CodeIllegalParameter, "请求编号不合法").Marshal())
		return
	}
	if !commandIDPattern.MatchString(convID) {
		c.send(BuildError(reqID, convID, errcode.CodeIllegalParameter, "会话不存在").Marshal())
		return
	}
	if c.registry != nil && !c.registry.IsAuthenticated(ctx, c) {
		c.writeErrorAndMaybeClose(reqID, convID, errcode.Unauthorized("登录已失效"))
		return
	}
	if c.commands == nil {
		c.send(BuildError(reqID, convID, errcode.CodeUnError, "服务未就绪").Marshal())
		return
	}

	var err error
	switch cmd.Type {
	case EventMessageSend:
		err = c.handleMessageSend(ctx, reqID, convID, cmd.Payload)
	case EventFAQSelect:
		err = c.handleFAQSelect(ctx, reqID, convID, cmd.Payload)
	case EventStaffNoteAdd:
		err = c.handleStaffNoteAdd(ctx, reqID, convID, cmd.Payload)
	case EventConversationSync:
		err = c.handleConversationSync(ctx, reqID, convID, cmd.Payload)
	case EventConversationRead:
		err = c.handleConversationRead(ctx, reqID, convID, cmd.Payload)
	case EventMessageDeliveryAck:
		err = c.handleDeliveryAck(ctx, reqID, convID, cmd.Payload)
	default:
		err = errcode.IllegalParam("不认识的命令")
	}

	if err != nil && c.ctx.Err() == nil {
		c.writeErrorAndMaybeClose(reqID, convID, err)
	}
}

func (c *Connection) writeErrorAndMaybeClose(reqID, convID string, err error) {
	var bizErr *errcode.BizError
	if errors.As(err, &bizErr) {
		c.draining = bizErr.HTTPStatus == 401 || bizErr.Code == errcode.CodeUnauthorized
		frame := BuildError(reqID, convID, bizErr.Code, bizErr.Msg).Marshal()
		if !c.enqueue(outboundFrame{data: frame, closeAfter: c.draining}) {
			c.closeSlowClient()
		}
		return
	}
	logger.L().Warn("ws command unhandled error",
		zap.String("actorType", c.actorType),
		zap.String("actorId", c.actorID),
		zap.String("requestId", reqID),
	)
	c.send(BuildError(reqID, convID, errcode.CodeUnError, "系统异常").Marshal())
}

func (c *Connection) handleMessageSend(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	if !c.TryAcquireSend() {
		return errcode.IllegalParam("发送过于频繁")
	}
	var p struct {
		ClientMsgID   string   `json:"client_msg_id"`
		Content       string   `json:"content"`
		AttachmentIDs []string `json:"attachment_ids"`
	}
	if len(rawPayload) != 0 && json.Unmarshal(rawPayload, &p) != nil {
		return errcode.IllegalParam("消息格式不正确")
	}
	msg, err := c.commands.SendMessage(ctx, c.actorType, c.actorID, convID, p.ClientMsgID, p.Content, p.AttachmentIDs)
	if err != nil {
		return err
	}
	c.send(BuildMessageAccepted(reqID, *msg).Marshal())
	return nil
}

func (c *Connection) handleFAQSelect(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	if c.actorType != port.ActorCustomer {
		return errcode.Forbidden("没有会话权限")
	}
	if !c.TryAcquireSend() {
		return errcode.IllegalParam("发送过于频繁")
	}
	var p struct {
		ClientMsgID string `json:"client_msg_id"`
		FAQID       string `json:"faq_id"`
	}
	if len(rawPayload) != 0 && json.Unmarshal(rawPayload, &p) != nil {
		return errcode.IllegalParam("消息格式不正确")
	}
	msg, err := c.commands.SelectFAQ(ctx, c.actorType, c.actorID, convID, p.ClientMsgID, p.FAQID)
	if err != nil {
		return err
	}
	c.send(BuildMessageAccepted(reqID, *msg).Marshal())
	return nil
}

func (c *Connection) handleStaffNoteAdd(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	if c.actorType != port.ActorStaff {
		return errcode.Forbidden("没有备注权限")
	}
	if !c.TryAcquireSend() {
		return errcode.IllegalParam("发送过于频繁")
	}
	var p struct {
		Content string `json:"content"`
	}
	if len(rawPayload) != 0 && json.Unmarshal(rawPayload, &p) != nil {
		return errcode.IllegalParam("消息格式不正确")
	}
	note, err := c.commands.AddNote(ctx, c.actorID, convID, p.Content, c.sessionID)
	if err != nil {
		return err
	}
	env := BuildStaffNoteCreated(*note).WithNewEventID()
	env.RequestID = reqID
	c.send(env.Marshal())
	return nil
}

func (c *Connection) handleConversationSync(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	var p struct {
		LastReceivedSeq *int64 `json:"last_received_seq"`
	}
	if json.Unmarshal(rawPayload, &p) != nil || p.LastReceivedSeq == nil {
		return errcode.IllegalParam("同步序号不合法")
	}
	cursor := *p.LastReceivedSeq

	c.BeginSync(convID)
	watermark := cursor
	hasMore := false
	pageSize := c.historyPageSize()

	for page := 0; page < maxSyncPages; page++ {
		batch, err := c.commands.Sync(ctx, c.actorType, c.actorID, convID, cursor, pageSize)
		if err != nil {
			c.CancelSync(convID)
			return err
		}
		watermark = batch.Watermark
		if len(batch.Messages) == 0 {
			hasMore = false
			break
		}
		for _, msg := range batch.Messages {
			if err := ctx.Err(); err != nil {
				c.CancelSync(convID)
				return err
			}
			c.send(BuildMessageCreated(msg).WithNewEventID().Marshal())
			cursor = msg.Seq
		}
		if cursor >= watermark || len(batch.Messages) < pageSize {
			hasMore = false
			break
		}
		hasMore = true
	}

	syncedSeq := watermark
	if hasMore {
		syncedSeq = cursor
	}
	c.completeSync(convID, watermark, BuildSyncComplete(reqID, convID, watermark, syncedSeq, hasMore).Marshal())
	return nil
}

func (c *Connection) handleConversationRead(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	var p struct {
		ReadSeq *int64 `json:"read_seq"`
	}
	if json.Unmarshal(rawPayload, &p) != nil || p.ReadSeq == nil {
		return errcode.IllegalParam("已读序号不合法")
	}
	seq, err := c.commands.MarkRead(ctx, c.actorType, c.actorID, convID, *p.ReadSeq)
	if err != nil {
		return err
	}
	c.send(BuildCursor(EventConversationRead, reqID, convID, "read_seq", seq, c.actorType).Marshal())
	return nil
}

func (c *Connection) handleDeliveryAck(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	var p struct {
		DeliveredSeq *int64 `json:"delivered_seq"`
	}
	if json.Unmarshal(rawPayload, &p) != nil || p.DeliveredSeq == nil {
		return errcode.IllegalParam("送达序号不合法")
	}
	seq, err := c.commands.AckDelivered(ctx, c.sessionID, c.actorType, c.actorID, convID, *p.DeliveredSeq)
	if err != nil {
		return err
	}
	c.send(BuildCursor(EventMessageDelivery, reqID, convID, "delivered_seq", seq, c.actorType).Marshal())
	return nil
}
