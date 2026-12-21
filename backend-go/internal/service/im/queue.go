package im

import (
	"context"
	"errors"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	taskPending   = "PENDING"
	taskAssigned  = "ASSIGNED"
	taskCancelled = "CANCELLED"
)

func assignmentEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return true
	}
	a := cfg.IM.Assign
	return a.Enabled || (a.LeaseSeconds == 0 && a.SweepBatch == 0)
}

// 转人工、退回排队和任务状态在同一事务落库，避免提交后旧回调覆盖新的领取结果。
func syncAssignment(db *gorm.DB, sess *model.IMSession, now time.Time, enabled bool) error {
	switch sess.Mode {
	case ModeQueueing:
		if enabled {
			return queueTask(db, sess, now)
		}
	case ModeHumanAgent:
		return markAssigned(db, sess, now)
	case ModeClosed:
		return cancelPending(db, []string{sess.SessionID}, now)
	}
	return nil
}

func markAssigned(db *gorm.DB, sess *model.IMSession, now time.Time) error {
	return db.Model(&model.IMAssignTask{}).Where("session_id = ?", sess.SessionID).
		Updates(map[string]any{"status": taskAssigned, "staff_id": sess.AssignedStaffID, "lease_owner": nil, "lease_until": nil, "updated_at": now}).Error
}

func cancelPending(db *gorm.DB, sessions []string, now time.Time) error {
	return db.Model(&model.IMAssignTask{}).Where("session_id IN ? AND status = ?", sessions, taskPending).
		Updates(map[string]any{"status": taskCancelled, "lease_owner": nil, "lease_until": nil, "updated_at": now}).Error
}

func queueTask(db *gorm.DB, sess *model.IMSession, now time.Time) error {
	task := model.IMAssignTask{
		TaskID: ids.NewID(), ConversationID: sess.ConversationID, SessionID: sess.SessionID, Status: taskPending,
		NextRunAt: now, QueuedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "session_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"status", "attempts", "next_run_at", "queued_at", "lease_until",
			"lease_owner", "staff_id", "notified", "updated_at",
		}),
	}).Create(&task).Error
}

// Enqueue 补登记排队任务，重复调用保留原排队位置、租约和提醒状态。
func (w *AssignWorker) Enqueue(ctx context.Context, conversationID, sessionID string) {
	if w.db == nil || !assignmentEnabled(w.cfg) || !IsValidID(conversationID) || !IsValidID(sessionID) {
		return
	}
	reportFailure("enqueue IM session", w.repairQueue(ctx, conversationID, sessionID))
}

func (w *AssignWorker) repairQueue(ctx context.Context, convID, sessionID string) error {
	return w.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		var sess model.IMSession
		err := LockForUpdate(db).Where("conversation_id = ? AND session_id = ?", convID, sessionID).Take(&sess).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !isUnassignedQueue(&sess) || !sess.ExpiresAt.After(time.Now()) {
			return nil
		}
		var task model.IMAssignTask
		err = db.Where("session_id = ?", sessionID).Take(&task).Error
		if err == nil && task.Status == taskPending {
			return nil
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return queueTask(db, &sess, time.Now())
	})
}

func isUnassignedQueue(sess *model.IMSession) bool {
	return sess != nil && sess.SessionKind == KindHuman && sess.Status == StatusOpen && sess.Mode == ModeQueueing && staffIDOf(sess) == ""
}

// PrepareRound 修复遗漏任务，再向超时客户发送一次繁忙提示。
func (w *AssignWorker) PrepareRound(ctx context.Context) {
	reportFailure("prepare IM assignment", w.prepareRound(ctx))
}

func (w *AssignWorker) prepareRound(ctx context.Context) error {
	if !assignmentEnabled(w.cfg) || w.db == nil {
		return nil
	}
	db := w.db.WithContext(ctx)
	now := time.Now()
	// 先过滤已有任务再限量，避免队首持续占满扫描窗口。
	var missing []model.IMSession
	err := db.Table("im_session AS s").Select("s.conversation_id,s.session_id").
		Where("s.session_kind = ? AND s.status = ? AND s.mode = ? AND s.expires_at > ?", KindHuman, StatusOpen, ModeQueueing, now).
		Where("(s.assigned_staff_id IS NULL OR s.assigned_staff_id = '')").
		Where("NOT EXISTS (SELECT 1 FROM im_assign_task a WHERE a.session_id = s.session_id AND a.status = ?)", taskPending).
		Order("s.id").Limit(w.sweepBatch()).Find(&missing).Error
	if err != nil {
		return err
	}
	for _, s := range missing {
		if err := w.repairQueue(ctx, s.ConversationID, s.SessionID); err != nil {
			return err
		}
	}
	if w.handoffSvc == nil {
		return nil
	}
	deadline := now.Add(-w.maxWaitDuration())
	var overdue []model.IMAssignTask
	err = db.Table("im_assign_task AS a").Select("a.*").Joins("JOIN im_session s ON s.session_id = a.session_id").
		Where("a.status = ? AND a.notified = 0 AND a.queued_at <= ?", taskPending, deadline).
		Where("s.status = ? AND s.mode = ? AND s.expires_at > ?", StatusOpen, ModeQueueing, now).
		Order("a.queued_at, a.id").Limit(w.sweepBatch()).Find(&overdue).Error
	if err != nil {
		return err
	}
	for i := range overdue {
		task := &overdue[i]
		if _, err := w.handoffSvc.notifyQueued(ctx, task.ConversationID, NoticeBusy, task, deadline); err != nil {
			return err
		}
	}
	return nil
}
