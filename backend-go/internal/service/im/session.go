package im

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type openSessions struct {
	agent, human *model.IMSession
	expired      []string
}

func loadOpenSessions(db *gorm.DB, convID string, now time.Time) (openSessions, error) {
	var rows []model.IMSession
	if err := db.Where("conversation_id = ? AND status = ?", convID, StatusOpen).Order("id DESC").Find(&rows).Error; err != nil {
		return openSessions{}, fmt.Errorf("load open IM sessions: %w", err)
	}
	var open openSessions
	for i := range rows {
		row := &rows[i]
		switch {
		case !row.ExpiresAt.After(now):
			open.expired = append(open.expired, row.SessionID)
		case row.Mode == ModeClosed:
			continue
		case row.SessionKind == KindHuman && open.human == nil && (row.Mode == ModeQueueing || row.Mode == ModeHumanAgent):
			open.human = row
		case row.SessionKind == KindAgent && open.agent == nil:
			open.agent = row
		}
	}
	return open, nil
}

func (o openSessions) active() *model.IMSession {
	if o.human != nil {
		return o.human
	}
	return o.agent
}

func (o openSessions) requireServing(staffID string) error {
	if o.human == nil || o.human.Mode != ModeHumanAgent || o.human.AssignedStaffID == nil || *o.human.AssignedStaffID != staffID {
		return errcode.Forbidden("没有接待权限")
	}
	return nil
}

// 调用方持有小会话行锁，关闭和撤销待分配任务必须同时生效。
func endExpired(db *gorm.DB, sessionIDs []string, now time.Time) error {
	if len(sessionIDs) == 0 {
		return nil
	}
	err := db.Model(&model.IMSession{}).Where("session_id IN ? AND status = ? AND expires_at <= ?", sessionIDs, StatusOpen, now).
		Updates(map[string]any{"status": StatusEnded, "mode": ModeClosed, "current_generation_id": nil, "ended_at": now, "updated_at": now}).Error
	if err != nil {
		return err
	}
	return cancelPending(db, sessionIDs, now)
}

func (t *conversationTx) createSession(kind, mode string, ttl time.Duration) (*model.IMSession, error) {
	sess := &model.IMSession{
		SessionID: ids.NewID(), ConversationID: t.conv.ConversationID, CustomerID: t.conv.CustomerID,
		SessionKind: kind, Mode: mode, Status: StatusOpen, StartedAt: t.now, ExpiresAt: t.now.Add(ttl),
		CreatedAt: t.now, UpdatedAt: t.now,
	}
	if err := t.db.Create(sess).Error; err != nil {
		return nil, fmt.Errorf("create IM session: %w", err)
	}
	return sess, nil
}

func (s *ChatService) dialogTTL(ctx context.Context, kind string) time.Duration {
	var agent, human int
	if reader := s.deps().sysCfg; reader != nil {
		agent, human = reader.GetDialogTTLHours(ctx)
	} else {
		var row model.IMDialogConfig
		if err := s.db.WithContext(ctx).Where("config_key IN ?", []string{"DEFAULT", "dialog"}).First(&row).Error; err == nil {
			if row.AgentSessionTTLHours != nil {
				agent = *row.AgentSessionTTLHours
			}
			if row.HumanSessionTTLHours != nil {
				human = *row.HumanSessionTTLHours
			}
		}
	}
	if kind == KindHuman {
		if human <= 0 {
			human = DefaultHumanTTLHours
		}
		return time.Duration(human) * time.Hour
	}
	if agent <= 0 {
		agent = DefaultAgentTTLHours
	}
	return time.Duration(agent) * time.Hour
}

func (s *ChatService) ensureConversation(ctx context.Context, customerID string) (*model.IMConversation, error) {
	db := s.db.WithContext(ctx)
	var conv model.IMConversation
	err := db.Where("customer_id = ?", customerID).Take(&conv).Error
	if err == nil {
		return &conv, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("find customer conversation: %w", err)
	}
	now := time.Now()
	conv = model.IMConversation{ConversationID: ids.NewID(), CustomerID: customerID, NextSeq: 1, CreatedAt: now, UpdatedAt: now}
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&conv).Error; err != nil {
			return err
		}
		return addMember(tx, conv.ConversationID, port.ActorCustomer, customerID, now)
	})
	if err == nil {
		return &conv, nil
	}
	// 并发首次打开由 customer_id 唯一键裁决。只在赢家提交后复用其大会话。
	var winner model.IMConversation
	if findErr := db.Where("customer_id = ?", customerID).Take(&winner).Error; findErr == nil {
		return &winner, nil
	}
	return nil, fmt.Errorf("create IM conversation: %w", err)
}

func addMember(db *gorm.DB, convID, actorType, actorID string, now time.Time) error {
	if actorType == port.ActorStaff {
		// 在大会话行锁内检查，重复接入保留原游标。
		var member model.IMConversationMember
		err := memberQuery(db, convID, actorType, actorID).Select("id").Take(&member).Error
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.IMConversationMember{
		MemberID: ids.NewID(), ConversationID: convID, ActorType: actorType, ActorID: actorID,
		JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}).Error
}

func memberQuery(db *gorm.DB, convID, actorType, actorID string) *gorm.DB {
	return db.Model(&model.IMConversationMember{}).Where("conversation_id = ? AND actor_type = ? AND actor_id = ?", convID, actorType, actorID)
}

func staffIDOf(sess *model.IMSession) string {
	if sess != nil && sess.AssignedStaffID != nil {
		return *sess.AssignedStaffID
	}
	return ""
}
