package im

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

// 一次写操作只修改一个消息流。和 eventbus 一样先锁大会话，再锁小会话。
// 事件 ID 只在当前事务内收集，提交成功后才唤醒投递器。
type conversationTx struct {
	db   *gorm.DB
	conv model.IMConversation
	now  time.Time
	openSessions
	changed  *model.IMSession
	eventIDs []string
}

func (s *ChatService) transact(ctx context.Context, conversationID string, run func(*conversationTx) error) error {
	if !IsValidID(conversationID) {
		return errcode.IllegalParam("会话不存在")
	}
	var t conversationTx
	// 接单时先串行取得坐席资料行，再按最新提交的接待数判断容量。
	// READ COMMITTED 避免等锁前的快照漏掉另一个刚刚提交的分配。
	err := s.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		t.db = db
		if err := findConversation(LockForUpdate(db), conversationID, &t.conv); err != nil {
			return err
		}
		t.now = time.Now()
		open, err := loadOpenSessions(LockForUpdate(db), t.conv.ConversationID, t.now)
		if err != nil {
			return err
		}
		t.openSessions = open
		if err := endExpired(db, open.expired, t.now); err != nil {
			return fmt.Errorf("expire IM sessions: %w", err)
		}
		if err := run(&t); err != nil {
			return err
		}
		if t.changed == nil {
			return nil
		}
		return t.flush()
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	if len(t.eventIDs) > 0 {
		if pub := s.deps().outboxPub; pub != nil {
			pub.Notify(t.eventIDs...)
		}
	}
	return nil
}

func findConversation(db *gorm.DB, id string, conv *model.IMConversation) error {
	err := db.Where("conversation_id = ?", id).Take(conv).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errcode.IllegalParam("会话不存在")
	}
	if err != nil {
		return fmt.Errorf("load IM conversation: %w", err)
	}
	return nil
}

func (t *conversationTx) touch(sess *model.IMSession, now time.Time) {
	t.changed = sess
	sess.UpdatedAt = now
	t.conv.UpdatedAt = now
}

func (t *conversationTx) flush() error {
	sess := t.changed
	if err := t.db.Model(sess).Select("Mode", "AssignedStaffID", "CurrentGenerationID", "Status", "EndedAt", "UpdatedAt").
		UpdateColumns(sess).Error; err != nil {
		return fmt.Errorf("update IM session: %w", err)
	}
	if err := t.db.Model(&t.conv).Select("NextSeq", "UpdatedAt").UpdateColumns(&t.conv).Error; err != nil {
		return fmt.Errorf("advance IM conversation: %w", err)
	}
	return nil
}

func (t *conversationTx) emit(event ws.EventEnvelope, audience, staffID, skipID string, seq *int64) error {
	now := time.Now()
	row := model.IMOutbox{
		EventID: ids.NewID(), AggregateID: t.conv.ConversationID, EventType: event.Type,
		PayloadJSON: ws.BuildOutboxPayload(audience, t.conv.CustomerID, staffID, seq, skipID, event),
		Status:      "PENDING", NextRetryAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := t.db.Create(&row).Error; err != nil {
		return fmt.Errorf("store IM outbox %s: %w", event.Type, err)
	}
	t.eventIDs = append(t.eventIDs, row.EventID)
	return nil
}
