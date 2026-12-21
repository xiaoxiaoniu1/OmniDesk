package agentgov

import (
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

// 领取和回写都带上尝试次数。租约过期被重新领取后，旧执行者不能覆盖新结果。
// MySQL 的 lease_until 为 DATETIME(3)，写入和比较统一使用毫秒精度。
func (s *Service) claim(due *gorm.DB, op *model.AgentOperation, now time.Time, stateColumn, state string) (bool, error) {
	until := now.Add(s.opts.LeaseDuration).Truncate(time.Millisecond)
	res := due.Where("id = ? AND attempts = ?", op.ID, op.Attempts).
		Updates(map[string]any{
			stateColumn: state, "lease_until": until, "attempts": gorm.Expr("attempts + 1"), "updated_at": now,
		})
	if res.Error != nil || res.RowsAffected == 0 {
		return false, res.Error
	}
	op.Attempts++
	op.LeaseUntil = &until
	return true, nil
}

func owned(db *gorm.DB, op *model.AgentOperation) *gorm.DB {
	return db.Model(&model.AgentOperation{}).
		Where("id = ? AND attempts = ? AND lease_until = ?", op.ID, op.Attempts, *op.LeaseUntil)
}

// 对账 UNKNOWN 和补偿 FAILED 共享退避与重试上限，其他结果直接释放租约。
func (s *Service) outcome(op *model.AgentOperation, status, code string) map[string]any {
	column, retry, manual, exhausted := "status", OpUnknown, OpManual, "RECONCILE_EXHAUSTED"
	if op.Status == OpSuccess {
		column, retry, manual, exhausted = "compensation_status", CompFailed, CompManual, "COMPENSATION_EXHAUSTED"
	}
	now := time.Now()
	updates := map[string]any{column: status, "lease_until": nil, "updated_at": now, "error_code": code}
	if status != retry {
		return updates
	}
	if op.Attempts >= s.opts.MaxAttempts {
		updates[column] = manual
		updates["error_code"] = nonEmpty(code, exhausted)
	} else {
		updates["next_retry_at"] = now.Add(s.opts.ReconcileBackoff)
	}
	return updates
}
