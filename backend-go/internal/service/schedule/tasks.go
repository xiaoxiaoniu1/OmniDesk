package schedule

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ParseStatus 解析并校验定时任务启停状态。
func ParseStatus(raw string) (string, error) {
	trimmed := strings.ToUpper(strings.TrimSpace(raw))
	if trimmed == "" {
		return "", errcode.IllegalParam("任务状态不能为空")
	}
	switch trimmed {
	case StatusEnabled, StatusDisabled:
		return trimmed, nil
	default:
		return "", errcode.IllegalParam("不支持的任务状态")
	}
}

// ListTasks 按可选状态与关键词（匹配 script 或 description，带 LIKE 转义）查询任务列表。
func (s *Service) ListTasks(ctx context.Context, rawStatus, rawKeyword string) ([]TaskItem, error) {
	var parsedStatus string
	if strings.TrimSpace(rawStatus) != "" {
		st, err := ParseStatus(rawStatus)
		if err != nil {
			return nil, err
		}
		parsedStatus = st
	}

	q := s.db.WithContext(ctx).Model(&model.ScheduleTask{})
	if parsedStatus != "" {
		q = q.Where("status = ?", parsedStatus)
	}
	if kw := strings.TrimSpace(rawKeyword); kw != "" {
		escaped := "%" + escapeLike(kw) + "%"
		q = q.Where("(script LIKE ? ESCAPE '!' OR description LIKE ? ESCAPE '!')", escaped, escaped)
	}

	var rows []model.ScheduleTask
	if err := q.Order("updated_at DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, errcode.Internal("查询定时任务列表失败")
	}
	out := make([]TaskItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, toTaskItem(r))
	}
	return out, nil
}

func (s *Service) taskConfig(cron, script, desc, status, operator string) (model.ScheduleTask, error) {
	var task model.ScheduleTask
	var err error
	if task.Cron, err = NormalizeAndValidateCron(cron); err != nil {
		return task, err
	}
	task.Script = strings.TrimSpace(script)
	if task.Script == "" {
		return task, errcode.IllegalParam("任务脚本不能为空")
	}
	if s.handler(task.Script) == nil {
		return task, errcode.IllegalParam("不存在的任务脚本，请从已注册脚本中选择")
	}
	if task.Status, err = ParseStatus(status); err != nil {
		return task, err
	}
	if task.Description, err = sanitizeDescription(desc); err != nil {
		return task, err
	}
	task.UpdatedBy = sanitizeOperator(operator)
	return task, nil
}

func reschedule(task *model.ScheduleTask) error {
	task.UpdatedAt = time.Now()
	task.NextRunAt = nil
	if task.Status == StatusEnabled {
		next, err := NextRunAt(task.Cron, task.UpdatedAt)
		if err != nil {
			return err
		}
		task.NextRunAt = &next
	}
	return nil
}

// CreateTask 校验并新增一条动态定时任务。
func (s *Service) CreateTask(ctx context.Context, rawCron, rawScript, rawDesc, rawStatus, operatorName string) (*TaskItem, error) {
	row, err := s.taskConfig(rawCron, rawScript, rawDesc, rawStatus, operatorName)
	if err != nil {
		return nil, err
	}
	if err = reschedule(&row); err != nil {
		return nil, err
	}
	row.TaskID = ids.NewID()
	row.CreatedAt = row.UpdatedAt
	if err = s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return nil, errcode.Internal("创建定时任务失败")
	}
	item := toTaskItem(row)
	return &item, nil
}

// UpdateTask 编辑既有定时任务并立即重算下次计划触发时间。
func (s *Service) UpdateTask(ctx context.Context, taskID, rawCron, rawScript, rawDesc, rawStatus, operatorName string) (*TaskItem, error) {
	return s.editTask(ctx, taskID, "更新定时任务失败", func(task *model.ScheduleTask) error {
		cfg, err := s.taskConfig(rawCron, rawScript, rawDesc, rawStatus, operatorName)
		if err != nil {
			return err
		}
		task.Cron, task.Script, task.Description = cfg.Cron, cfg.Script, cfg.Description
		task.Status, task.UpdatedBy = cfg.Status, cfg.UpdatedBy
		return nil
	})
}

// UpdateStatus 切换定时任务的开启/关闭状态。
func (s *Service) UpdateStatus(ctx context.Context, taskID, rawStatus, operatorName string) (*TaskItem, error) {
	status, err := ParseStatus(rawStatus)
	if err != nil {
		return nil, err
	}

	return s.editTask(ctx, taskID, "切换定时任务状态失败", func(task *model.ScheduleTask) error {
		task.Status, task.UpdatedBy = status, sanitizeOperator(operatorName)
		return nil
	})
}

// 编辑与启停锁定同一行后再读 cron，避免启用时把旧 cron 的触发时间写回。
// 只写配置字段，保留由调度器更新的 last_run_at。
func (s *Service) editTask(ctx context.Context, id, failure string, edit func(*model.ScheduleTask) error) (*TaskItem, error) {
	var item TaskItem
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		task, err := loadTask(tx, id, true)
		if err != nil {
			return err
		}
		if err = edit(task); err != nil {
			return err
		}
		if err = reschedule(task); err != nil {
			return err
		}
		if err = tx.Model(task).Select("cron", "script", "description", "status", "next_run_at", "updated_by", "updated_at").
			Updates(task).Error; err != nil {
			return errcode.Internal(failure)
		}
		item = toTaskItem(*task)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// DeleteTask 删除一条定时任务配置。
func (s *Service) DeleteTask(ctx context.Context, taskID, operatorName string) error {
	existing, err := loadTask(s.db.WithContext(ctx), taskID, false)
	if err != nil {
		return err
	}

	res := s.db.WithContext(ctx).Where("task_id = ?", existing.TaskID).Delete(&model.ScheduleTask{})

	if res.Error != nil {
		return errcode.Internal("删除定时任务失败")
	}
	if res.RowsAffected == 0 {
		return errcode.IllegalParam("定时任务不存在或已被删除")
	}
	logger.L().Info("定时任务已删除",
		zap.String("taskId", existing.TaskID),
		zap.String("script", existing.Script),
	)
	return nil
}

func loadTask(db *gorm.DB, taskID string, forUpdate bool) (*model.ScheduleTask, error) {
	trimmed := strings.TrimSpace(taskID)
	if trimmed == "" {
		return nil, errcode.IllegalParam("定时任务编号不能为空")
	}

	var row model.ScheduleTask
	q := db.Where("task_id = ?", trimmed)
	var result *gorm.DB
	switch {
	case !forUpdate:
		result = q.Take(&row)
	case db.Dialector.Name() == "sqlite":
		// SQLite 没有行级 FOR UPDATE，先取得写锁并读回当前配置，校验失败则回滚。
		result = q.Model(&row).Clauses(clause.Returning{}).UpdateColumn("updated_at", time.Now())
	default:
		result = q.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row)
	}
	if errors.Is(result.Error, gorm.ErrRecordNotFound) || (result.Error == nil && result.RowsAffected == 0) {
		return nil, errcode.IllegalParam("定时任务不存在")
	}
	if result.Error != nil {
		return nil, errcode.Internal("查询定时任务失败")
	}
	return &row, nil
}

func sanitizeDescription(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) > maxDescriptionLength {
		return "", errcode.IllegalParam("任务说明不能超过 512 个字符")
	}
	return trimmed, nil
}

func sanitizeOperator(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "管理员"
	}
	runes := []rune(trimmed)
	if len(runes) > 64 {
		return string(runes[:64])
	}
	return trimmed
}

var likeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func escapeLike(raw string) string { return likeEscaper.Replace(raw) }

func toTaskItem(row model.ScheduleTask) TaskItem {
	return TaskItem{
		TaskID:      row.TaskID,
		Cron:        row.Cron,
		Script:      row.Script,
		Status:      row.Status,
		Description: row.Description,
		NextRunAt:   row.NextRunAt,
		LastRunAt:   row.LastRunAt,
		UpdatedBy:   row.UpdatedBy,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}
