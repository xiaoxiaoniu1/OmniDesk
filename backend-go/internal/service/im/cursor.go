package im

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

const deliveredRedisPrefix = "im:delivered:"

func (s *ChatService) sessionTTLDuration() time.Duration {
	sec := 90
	if s.cfg != nil && s.cfg.IM.SessionTTLSeconds > 0 {
		sec = s.cfg.IM.SessionTTLSeconds
	}
	return time.Duration(sec) * time.Second
}

// MarkRead 单调推进成员已读游标并实时向对端连接广播 conversation.read。
func (s *ChatService) MarkRead(ctx context.Context, actorType, actorID, conversationID string, readSeq int64) (int64, error) {
	conv, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	if err != nil {
		return 0, err
	}
	if readSeq < 0 {
		return 0, errcode.IllegalParam("已读序号不合法")
	}

	db := s.db.WithContext(ctx)
	if readSeq > 0 && readSeq < conv.NextSeq {
		res := memberQuery(db, conv.ConversationID, actorType, actorID).
			Where("last_read_seq < ?", readSeq).Update("last_read_seq", readSeq)
		if res.Error != nil {
			return 0, fmt.Errorf("mark IM read: %w", res.Error)
		}
		if res.RowsAffected > 0 {
			s.broadcastCursor(ctx, *conv, actorType, ws.EventConversationRead, "read_seq", readSeq)
			return readSeq, nil
		}
	}
	// 旧回执、越界请求以及竞争失败者都返回实际游标，不重复推送。
	var member model.IMConversationMember
	err = memberQuery(db, conv.ConversationID, actorType, actorID).Select("last_read_seq").Take(&member).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	return member.LastReadSeq, err
}

// 比较非负十进制字符串，避免 Lua 浮点数丢失大于 2^53 的序号精度。
// 原子地返回旧值，只有推进游标的调用者才有权广播。
var advanceDelivered = redis.NewScript(`
local prev = redis.call('GET', KEYS[1]) or '0'
local next = ARGV[1]
if #next > #prev or (#next == #prev and next > prev) then
  redis.call('SET', KEYS[1], next, 'PX', ARGV[2])
end
return prev
`)

// AckDelivered 在 Redis 中单调记录当前连接送达游标并广播 message.delivery。
func (s *ChatService) AckDelivered(ctx context.Context, connSessionID, actorType, actorID, conversationID string, deliveredSeq int64) (int64, error) {
	conv, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	if err != nil {
		return 0, err
	}
	if deliveredSeq < 0 || !IsValidID(connSessionID) {
		return 0, errcode.IllegalParam("送达序号不合法")
	}

	if deliveredSeq >= conv.NextSeq {
		deliveredSeq = 0
	}
	var prev int64
	if s.rdb != nil {
		key := deliveredRedisPrefix + connSessionID + ":" + conv.ConversationID
		prev, err = advanceDelivered.Run(ctx, s.rdb, []string{key}, deliveredSeq, s.sessionTTLDuration().Milliseconds()).Int64()
		if err != nil {
			return 0, fmt.Errorf("ack IM delivery: %w", err)
		}
	}
	if deliveredSeq <= prev {
		return prev, nil
	}
	s.broadcastCursor(ctx, *conv, actorType, ws.EventMessageDelivery, "delivered_seq", deliveredSeq)
	return deliveredSeq, nil
}

func (s *ChatService) broadcastCursor(ctx context.Context, conv model.IMConversation, actorType, eventType, field string, seq int64) {
	rt := s.deps().realtimePort
	if rt == nil {
		return
	}
	human, err := servingHuman(s.db.WithContext(ctx), conv.ConversationID)
	if err != nil {
		reportFailure("resolve cursor audience", err)
		return
	}
	audience := ws.AudienceCustomer
	staffID := staffIDOf(human)
	if actorType == port.ActorStaff || staffID != "" {
		audience = ws.AudienceCustomerAssigned
	} else if human != nil && human.Mode == ModeQueueing {
		audience = ws.AudienceCustomerAllStaff
	}
	reportFailure("deliver IM cursor", rt.DeliverToAudience(ctx, port.AudienceDelivery{
		Audience: audience, ConversationID: conv.ConversationID, CustomerID: conv.CustomerID, AssignedStaffID: staffID,
		FrameJSON: ws.BuildCursor(eventType, "", conv.ConversationID, field, seq, actorType).Marshal(),
	}))
}
