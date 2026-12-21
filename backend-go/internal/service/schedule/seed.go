package schedule

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
	"gorm.io/gorm/clause"
)

// SeedBuiltInTasksIfEmpty 当 schedule_task 表为空时，按确定性 task_id 幂等种子化全部已注册内置任务。
func (s *Service) SeedBuiltInTasksIfEmpty(ctx context.Context) error {
	handlers := s.sortedHandlers()
	if len(handlers) == 0 {
		return nil
	}

	var count int64
	if err := s.db.WithContext(ctx).Model(&model.ScheduleTask{}).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	now := time.Now().In(time.Local)
	rows := make([]model.ScheduleTask, 0, len(handlers))
	for _, h := range handlers {
		cronExpr, err := NormalizeAndValidateCron(h.DefaultCron())
		if err != nil {
			logger.L().Warn("内置定时任务默认 cron 非法，跳过种子化",
				zap.String("script", h.ScriptCode()),
				zap.Error(err),
			)
			continue
		}
		next, err := NextRunAt(cronExpr, now)
		if err != nil {
			continue
		}
		desc, err := sanitizeDescription(h.DefaultDescription())
		if err != nil {
			desc = ""
		}
		row := model.ScheduleTask{
			TaskID:      BuiltInTaskID(h.ScriptCode()),
			Cron:        cronExpr,
			Script:      h.ScriptCode(),
			Status:      StatusEnabled,
			Description: desc,
			NextRunAt:   &next,
			LastRunAt:   nil,
			UpdatedBy:   "系统内置",
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	res := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "task_id"}}, DoNothing: true,
	}).Create(&rows)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		logger.L().Info("内置定时任务已初始化", zap.Int64("count", res.RowsAffected))
	}
	return nil
}

// BuiltInTaskID 生成内置定时任务的确定性 32 位 MD5 主键（保证多实例启动幂等）。
func BuiltInTaskID(scriptCode string) string {
	sum := md5.Sum([]byte("builtin-schedule:" + scriptCode))
	return hex.EncodeToString(sum[:])
}
