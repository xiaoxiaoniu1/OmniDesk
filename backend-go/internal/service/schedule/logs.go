package schedule

import (
	"context"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
)

// ListLogs 分页查询指定定时任务的执行历史日志。
func (s *Service) ListLogs(ctx context.Context, taskID string, page, pageSize int) (*TaskLogPage, error) {
	existing, err := loadTask(s.db.WithContext(ctx), taskID, false)
	if err != nil {
		return nil, err
	}
	safePage, safeSize := max(1, page), min(maxPageSize, max(1, pageSize))
	q := s.db.WithContext(ctx).Model(&model.ScheduleTaskLog{}).Where("task_id = ?", existing.TaskID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, errcode.Internal("查询定时任务日志总数失败")
	}
	items := make([]TaskLogItem, 0)
	if total > 0 && int64(safePage-1) <= (total-1)/int64(safeSize) {
		var rows []model.ScheduleTaskLog
		offset := (safePage - 1) * safeSize
		if err := q.Order("id DESC").
			Offset(offset).
			Limit(safeSize).
			Find(&rows).Error; err != nil {
			return nil, errcode.Internal("查询定时任务执行日志失败")
		}
		for _, r := range rows {
			items = append(items, toLogItem(r))
		}
	}
	return &TaskLogPage{
		Items:    items,
		Total:    total,
		Page:     safePage,
		PageSize: safeSize,
	}, nil
}

// PurgeExpiredLogs 按保留天数分批清理过期执行日志。
func (s *Service) PurgeExpiredLogs(ctx context.Context) (int64, error) {
	s.mu.RLock()
	days := s.logRetentionDays
	s.mu.RUnlock()
	if days <= 0 {
		return 0, nil
	}
	before := time.Now().In(time.Local).AddDate(0, 0, -days)
	var total int64

	for round := 0; round < logPurgeMaxRounds; round++ {
		var idsToDelete []int64
		if err := s.db.WithContext(ctx).Model(&model.ScheduleTaskLog{}).
			Where("executed_at < ?", before).
			Order("id ASC").
			Limit(logPurgeBatchSize).
			Pluck("id", &idsToDelete).Error; err != nil {
			return total, err
		}
		if len(idsToDelete) == 0 {
			break
		}
		res := s.db.WithContext(ctx).Where("id IN ?", idsToDelete).Delete(&model.ScheduleTaskLog{})
		if res.Error != nil {
			return total, res.Error
		}
		total += res.RowsAffected
		if len(idsToDelete) < logPurgeBatchSize {
			break
		}
	}
	return total, nil
}

func (s *Service) persistLog(ctx context.Context, task model.ScheduleTask, start, finishedAt time.Time, status, result string) {
	elapsed := finishedAt.Sub(start).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	s.mu.RLock()
	pod := s.podName
	s.mu.RUnlock()
	if pod == "" {
		pod = "local-instance"
	}
	finCopy := finishedAt
	logRow := model.ScheduleTaskLog{
		TaskID:     task.TaskID,
		Script:     task.Script,
		Pod:        pod,
		Status:     status,
		Result:     result,
		ExecutedAt: start,
		FinishedAt: &finCopy,
		ElapsedMs:  elapsed,
	}

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := s.db.WithContext(writeCtx).Create(&logRow).Error

	if err != nil {
		logger.L().Warn("定时任务执行记录落库失败",
			zap.String("taskId", task.TaskID),
			zap.String("script", task.Script),
			zap.Error(err),
		)
	}
}

func summarizeError(err error) string {
	if err == nil {
		return "unknown"
	}
	cleaned := strings.Join(strings.Fields(err.Error()), " ")
	runes := []rune(cleaned)
	if len(runes) > 240 {
		cleaned = string(runes[:240]) + "..."
	}
	return cleaned
}

func toLogItem(row model.ScheduleTaskLog) TaskLogItem {
	return TaskLogItem{
		ID:         row.ID,
		TaskID:     row.TaskID,
		Script:     row.Script,
		Pod:        row.Pod,
		Status:     row.Status,
		Result:     row.Result,
		ExecutedAt: row.ExecutedAt,
		FinishedAt: row.FinishedAt,
		ElapsedMs:  row.ElapsedMs,
	}
}
