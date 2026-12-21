package eventbus

import (
	"context"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
)

// 以本轮消息为上界读取同一小会话，避免并发追问混入旧轮历史。
func (b *Bus) buildRequest(ctx context.Context, sess *model.IMSession, turn *aiRequestFields) (*aiv1.AgentReplyRequest, error) {
	db := b.db.WithContext(ctx)
	upper := db.Model(&model.IMMessage{}).Select("seq").
		Where("message_id = ? AND session_id = ? AND conversation_id = ? AND sender_type = ?",
			turn.UserMessageID, sess.SessionID, sess.ConversationID, imservice.SenderCustomer)
	var rows []model.IMMessage
	err := db.Where("conversation_id = ? AND session_id = ? AND seq <= (?)", sess.ConversationID, sess.SessionID, upper).
		Order("seq DESC").Limit(b.historyLimit()).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	req := &aiv1.AgentReplyRequest{
		ConversationId: sess.ConversationID,
		SessionId:      sess.SessionID,
		CustomerId:     sess.CustomerID,
		UserMessageId:  turn.UserMessageID,
		GenerationId:   turn.GenerationID,
		ChannelMode:    "DUAL_CHANNEL",
		History:        make([]*aiv1.HistoryMessage, 0, len(rows)),
	}
	var ids []string
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].MessageType == imservice.MsgTypeWelcome || rows[i].MessageType == imservice.MsgTypeCard {
			continue
		}
		w := imservice.ParseMessageWire(rows[i])
		msg := &aiv1.HistoryMessage{
			MessageId:   w.MessageID,
			Seq:         w.Seq,
			SenderType:  w.SenderType,
			MessageType: w.MessageType,
			Content:     w.Content,
			CreatedAtMs: w.ServerTime,
		}
		for _, att := range w.Attachments {
			if att.ID != "" {
				ids = append(ids, att.ID)
			}
			msg.Attachments = append(msg.Attachments, &aiv1.AttachmentMeta{
				AttachmentId: att.ID,
				Name:         att.Name,
				Mime:         att.Mime,
				Size:         att.Size,
			})
		}
		req.History = append(req.History, msg)
	}
	if len(ids) > 0 {
		if err := b.signAttachments(ctx, ids, req.History); err != nil {
			return nil, err
		}
	}
	req.UserQuestion, req.CurrentAttachments = coalesce(req.History)
	return req, nil
}

func (b *Bus) signAttachments(ctx context.Context, ids []string, history []*aiv1.HistoryMessage) error {
	var rows []model.IMAttachment
	if err := b.db.WithContext(ctx).Select("attachment_id", "object_key").
		Where("attachment_id IN ?", ids).Find(&rows).Error; err != nil {
		return err
	}
	urls := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.ObjectKey != "" {
			urls[row.AttachmentID] = b.signer.PrivateDownloadURL(row.ObjectKey, 2*time.Hour)
		}
	}
	for _, msg := range history {
		for _, att := range msg.Attachments {
			att.SignedUrl = urls[att.AttachmentId]
		}
	}
	return nil
}

// 仅合并末尾连续的客户消息。纯媒体轮次保留空问题，混合轮次按原顺序插入占位符。
func coalesce(history []*aiv1.HistoryMessage) (string, []*aiv1.AttachmentMeta) {
	first := len(history)
	for first > 0 && history[first-1].GetSenderType() == imservice.SenderCustomer {
		first--
	}
	pending := history[first:]
	pieces := make([]string, 0, len(pending))
	var attachments []*aiv1.AttachmentMeta
	seen := make(map[string]struct{})
	hasText := false
	for _, msg := range pending {
		for _, att := range msg.GetAttachments() {
			id := att.GetAttachmentId()
			if _, exists := seen[id]; !exists && id != "" {
				seen[id] = struct{}{}
				attachments = append(attachments, att)
			}
		}
		if text := strings.TrimSpace(msg.GetContent()); text != "" {
			hasText = true
			pieces = append(pieces, text)
			continue
		}
		if len(msg.GetAttachments()) == 0 {
			continue
		}
		if msg.GetMessageType() == imservice.MsgTypeVideo {
			pieces = append(pieces, "[视频]")
		} else {
			pieces = append(pieces, "[图片]")
		}
	}
	if !hasText {
		return "", attachments
	}
	return strings.Join(pieces, "；"), attachments
}
