package agentgov

import (
	"context"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

// CleanupExpired 按保留期分批清理已终结的 agent_task 与 agent_operation 记录（兼容 MySQL 与 SQLite）。
func (s *Service) CleanupExpired(ctx context.Context) (int, error) {
	if !s.opts.Enabled {
		return 0, nil
	}

	const batchSize = 500
	now := time.Now()
	db := s.db.WithContext(ctx)
	// 待对账和待补偿操作仍依赖任务头核实终态及用户可见性。
	active := []string{OpPending, OpUnknown}
	compensating := []string{CompPending, CompCompensating, CompFailed}
	liveOps := db.Model(&model.AgentOperation{}).Select("1").
		Where("agent_operation.task_id = agent_task.task_id").
		Where("status IN ? OR compensation_status IN ?", active, compensating)
	tasks := db.Model(&model.AgentTask{}).Where("NOT EXISTS (?)", liveOps).
		Where("status != ? AND updated_at < ?", TaskRunning, now.AddDate(0, 0, -max(1, s.opts.TaskRetentionDays)))
	ops := db.Model(&model.AgentOperation{}).
		Where("status NOT IN ? AND compensation_status NOT IN ? AND updated_at < ?",
			active, compensating,
			now.AddDate(0, 0, -max(1, s.opts.OperationRetentionDays)))
	total := 0
	for _, q := range []*gorm.DB{tasks, ops} {
		for range 10 {
			var ids []int64
			if err := q.Session(&gorm.Session{}).Order("id ASC").Limit(batchSize).Pluck("id", &ids).Error; err != nil {
				return total, err
			}
			if len(ids) == 0 {
				break
			}
			// 删除时再次校验状态，避免误删刚进入重试的记录。
			res := q.Session(&gorm.Session{}).Where("id IN ?", ids).Delete(q.Statement.Model)
			if res.Error != nil {
				return total, res.Error
			}
			total += int(res.RowsAffected)
			if len(ids) < batchSize {
				break
			}
		}
	}
	return total, nil
}
