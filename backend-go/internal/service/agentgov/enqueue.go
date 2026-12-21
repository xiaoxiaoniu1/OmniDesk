package agentgov

import (
	"context"
	"errors"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 工具回写和对账都可能晚于任务扫描。MySQL 先锁任务头，再写 WAL，
// 与可见性标记和补偿扫描保持相同顺序。工单操作本身始终在事务外。
func (s *Service) saveSuccess(db *gorm.DB, id string, claim *model.AgentOperation, updates map[string]any, now time.Time) error {
	write := func(tx *gorm.DB) *gorm.DB {
		q := unsettled(tx, id)
		if claim != nil {
			q = owned(q, claim)
		}
		return q.Updates(updates)
	}
	if !s.opts.CompensationEnabled || s.opts.ShadowOnly {
		return write(db).Error
	}
	return db.Transaction(func(tx *gorm.DB) error {
		// SQLite 只有一个写者且不支持行锁，先执行实际写入以免并发读锁升级死锁。
		writeFirst := tx.Dialector.Name() == "sqlite"
		if writeFirst {
			if res := write(tx); res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
		}
		taskID := tx.Model(&model.AgentOperation{}).Select("task_id").Where("operation_id = ?", id)
		var task model.AgentTask
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("task_id = (?)", taskID).Take(&task).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if !writeFirst {
			if res := write(tx); res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
		}
		if task.UserVisible != 0 || (task.Status != TaskFailed && task.Status != TaskAbandoned) ||
			task.FinishedAt == nil || task.FinishedAt.After(now.Add(-s.opts.CompensationGrace)) {
			return nil
		}
		if claim == nil && task.CompensationScanned == 0 {
			return nil
		}
		return enqueueOperations(tx, task.TaskID, id, now)
	})
}

func (s *Service) enqueueDueTasks(ctx context.Context, now time.Time) error {
	db := s.db.WithContext(ctx)
	due := func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.AgentTask{}).
			Where("status IN ? AND user_visible = 0 AND compensation_scanned = 0 AND finished_at <= ?",
				[]string{TaskFailed, TaskAbandoned}, now.Add(-s.opts.CompensationGrace))
	}
	var ids []string
	if err := due(db).Order("finished_at ASC, id ASC").Limit(s.opts.BatchSize).Pluck("task_id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		// 单个任务及其全部操作一起提交，避免扫描标记先提交后漏补偿。
		if err := db.Transaction(func(tx *gorm.DB) error {
			res := due(tx).Where("task_id = ?", id).Updates(map[string]any{"compensation_scanned": 1, "updated_at": now})
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
			return enqueueOperations(tx, id, "", now)
		}); err != nil {
			return err
		}
	}
	return nil
}

func enqueueOperations(tx *gorm.DB, taskID, operationID string, now time.Time) error {
	q := tx.Model(&model.AgentOperation{}).
		Where("task_id = ? AND status = ? AND compensation_status = ?", taskID, OpSuccess, CompNone)
	manual := map[string]any{"compensation_status": CompManual, "updated_at": now}
	if operationID != "" {
		q = q.Where("operation_id = ?", operationID)
		manual["error_code"] = "IRREVERSIBLE"
	}
	const reversible = "side_effect_level = ? AND operation_kind = ?"
	if err := q.Session(&gorm.Session{}).Where(reversible, SideEffectReversible, KindWorkOrderCreate).
		Updates(map[string]any{"compensation_status": CompPending, "next_retry_at": now, "updated_at": now}).Error; err != nil {
		return err
	}
	return q.Where("NOT ("+reversible+")", SideEffectReversible, KindWorkOrderCreate).Updates(manual).Error
}
