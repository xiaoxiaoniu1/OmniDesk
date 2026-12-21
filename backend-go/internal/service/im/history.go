package im

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

// CheckReadable 校验客户或坐席对指定大会话是否具备读取权限。
func (s *ChatService) CheckReadable(ctx context.Context, actorType, actorID, conversationID string) error {
	_, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	return err
}

func (s *ChatService) requireReadable(ctx context.Context, actorType, actorID, conversationID string) (*model.IMConversation, error) {
	conversationID = strings.TrimSpace(conversationID)
	if !IsValidID(conversationID) {
		return nil, errcode.IllegalParam("会话不存在")
	}

	db := s.db.WithContext(ctx)
	var conv model.IMConversation
	if err := findConversation(db, conversationID, &conv); err != nil {
		return nil, err
	}
	switch actorType {
	case port.ActorCustomer:
		if conv.CustomerID == actorID {
			return &conv, nil
		}
	case port.ActorStaff:
		human, err := servingHuman(db, conversationID)
		if err != nil {
			return nil, err
		}
		if human != nil {
			return &conv, nil
		}
		var member model.IMConversationMember
		err = memberQuery(db, conversationID, actorType, actorID).Select("id").Take(&member).Error
		if err == nil {
			return &conv, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	return nil, errcode.Forbidden("没有会话权限")
}

func servingHuman(db *gorm.DB, id string) (*model.IMSession, error) {
	var row model.IMSession
	res := activeStaffSessions(db, time.Now()).Where("conversation_id = ?", id).
		Order("id DESC").Limit(1).Find(&row)
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	return &row, nil
}

func visibleMessages(db *gorm.DB, actorType, convID string) *gorm.DB {
	q := db.Where("conversation_id = ?", convID)
	if actorType != port.ActorStaff {
		return q
	}
	hiddenJSONs := []string{
		EncodeContentJSON(ContentPayloadOptions{Text: NoticeRequeue}),
		EncodeContentJSON(ContentPayloadOptions{Text: NoticeBusy}),
	}
	return q.Where("NOT (sender_type = ? AND content_json IN ?)", SenderSystem, hiddenJSONs)
}

// Sync 按 (lastReceivedSeq, watermark] 区间补齐断线期间缺失的历史消息。
func (s *ChatService) Sync(ctx context.Context, actorType, actorID, conversationID string, lastReceivedSeq int64, limit int) (*ws.SyncPage, error) {
	conv, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	watermark := conv.NextSeq - 1
	if lastReceivedSeq < 0 || lastReceivedSeq > watermark {
		return nil, errcode.IllegalParam("同步序号超出范围")
	}

	pageSize := s.clampLimit(limit)

	q := visibleMessages(s.db.WithContext(ctx), actorType, conv.ConversationID).Where("seq > ? AND seq <= ?", lastReceivedSeq, watermark)
	var rows []model.IMMessage
	if err := q.Order("seq ASC").Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, err
	}

	msgs := make([]ws.MessageWire, 0, len(rows))
	for _, r := range rows {
		msgs = append(msgs, ParseMessageWire(r))
	}
	return &ws.SyncPage{
		Watermark: watermark,
		Messages:  msgs,
	}, nil
}

// ListMessages 按 before_seq 向前分页查询会话消息，页内按 seq 升序返回。
func (s *ChatService) ListMessages(ctx context.Context, actorType, actorID, conversationID string, beforeSeq *int64, limit int) ([]MessageDTO, error) {
	conv, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	q := visibleMessages(s.db.WithContext(ctx), actorType, conv.ConversationID)
	if beforeSeq != nil {
		q = q.Where("seq < ?", *beforeSeq)
	}
	var rows []model.IMMessage
	if err := q.Order("seq DESC").Limit(s.clampLimit(limit)).Find(&rows).Error; err != nil {
		return nil, err
	}
	slices.Reverse(rows)
	out := make([]MessageDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, MessageDTOFromWire(ParseMessageWire(r)))
	}
	return out, nil
}
