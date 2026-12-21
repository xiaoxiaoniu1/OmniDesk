package im

import (
	"context"
	"fmt"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MaintenanceHandlers 导出可注册到动态定时任务调度器的内置 IM 维护脚本切片。
func MaintenanceHandlers(cfg *config.Config, db *gorm.DB, attSvc *AttachmentService, assignWorker *AssignWorker) []port.ScheduleHandler {
	handlers := []port.ScheduleHandler{
		&sessionOutboxMaintenanceHandler{cfg: cfg, db: db},
	}
	if attSvc != nil {
		handlers = append(handlers, &attachmentCleanupHandler{attSvc: attSvc})
	}
	if assignWorker != nil {
		handlers = append(handlers, &assignSweepHandler{worker: assignWorker})
	}
	return handlers
}

type sessionOutboxMaintenanceHandler struct {
	cfg *config.Config
	db  *gorm.DB
}

func (h *sessionOutboxMaintenanceHandler) ScriptCode() string { return "im_session_maintenance" }
func (h *sessionOutboxMaintenanceHandler) DisplayName() string {
	return "IM 到期会话与 Outbox 清理"
}
func (h *sessionOutboxMaintenanceHandler) DefaultCron() string { return "*/30 * * * * *" }
func (h *sessionOutboxMaintenanceHandler) DefaultDescription() string {
	return "结束到期小会话并分批清理已完成的 Outbox 事件"
}

func (h *sessionOutboxMaintenanceHandler) Execute(ctx context.Context) (string, error) {
	if h.db == nil {
		return "skipped: nil db", nil
	}
	now := time.Now()
	expired, err := expireBatches(h.db.WithContext(ctx), now)
	if err != nil {
		return "", err
	}

	retentionHours := 24
	if h.cfg != nil && h.cfg.IM.OutboxRetentionHours > 0 {
		retentionHours = h.cfg.IM.OutboxRetentionHours
	}
	cutoff := now.Add(-time.Duration(retentionHours) * time.Hour)

	var doneIDs []int64
	if err := h.db.WithContext(ctx).Model(&model.IMOutbox{}).
		Where("status = ? AND updated_at < ?", "DONE", cutoff).
		Order("id ASC").
		Limit(500).
		Pluck("id", &doneIDs).Error; err != nil {
		return "", err
	}
	var purged int64
	if len(doneIDs) > 0 {
		delRes := h.db.WithContext(ctx).Where("id IN ?", doneIDs).Delete(&model.IMOutbox{})
		if delRes.Error != nil {
			return "", delRes.Error
		}
		purged = delRes.RowsAffected
	}
	return fmt.Sprintf("expired_sessions=%d purged_outbox=%d", expired, purged), nil
}

// 按批释放锁，避免一次维护长时间占用所有过期会话。
func expireBatches(db *gorm.DB, now time.Time) (int, error) {
	const limit = 500
	total := 0
	for {
		var ids []string
		err := db.Transaction(func(tx *gorm.DB) error {
			q := tx.Model(&model.IMSession{})
			if tx.Dialector.Name() == "mysql" {
				q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
			}
			err := q.
				Where("status = ? AND expires_at <= ?", StatusOpen, now).
				Order("expires_at, id").Limit(limit).Pluck("session_id", &ids).Error
			if err != nil {
				return err
			}
			return endExpired(tx, ids, now)
		})
		if err != nil {
			return total, err
		}
		total += len(ids)
		if len(ids) < limit {
			return total, nil
		}
	}
}

type attachmentCleanupHandler struct {
	attSvc *AttachmentService
}

func (h *attachmentCleanupHandler) ScriptCode() string  { return "im_attachment_cleanup" }
func (h *attachmentCleanupHandler) DisplayName() string { return "未发送过期媒体附件回收" }
func (h *attachmentCleanupHandler) DefaultCron() string { return "0 * * * *" }
func (h *attachmentCleanupHandler) DefaultDescription() string {
	return "定期回收未发送的过期图片和视频附件"
}

func (h *attachmentCleanupHandler) Execute(ctx context.Context) (string, error) {
	removed, err := h.attSvc.CleanupExpired(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed_attachments=%d", removed), nil
}

type assignSweepHandler struct {
	worker *AssignWorker
}

func (h *assignSweepHandler) ScriptCode() string  { return "im_staff_assign_sweep" }
func (h *assignSweepHandler) DisplayName() string { return "人工排队会话分配巡检" }
func (h *assignSweepHandler) DefaultCron() string { return "* * * * *" }
func (h *assignSweepHandler) DefaultDescription() string {
	return "转人工排队会话自动分配巡检"
}

func (h *assignSweepHandler) Execute(ctx context.Context) (string, error) {
	if err := h.worker.prepareRound(ctx); err != nil {
		return "", err
	}
	assigned, err := h.worker.DistributeOnce(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("assigned=%v", assigned), nil
}
