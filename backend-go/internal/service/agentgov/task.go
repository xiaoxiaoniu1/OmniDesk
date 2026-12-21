package agentgov

import (
	"context"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

// StartTaskInput 描述开启一轮 Agent 任务头的上下文。
type StartTaskInput struct {
	TaskID          string
	ConversationID  string
	SessionID       string
	CustomerID      string
	GenerationID    string
	SourceMessageID string
	StartedAt       time.Time
}

// StartTask 在 Agent 回复轮次启动时登记 RUNNING 任务头。
func (s *Service) StartTask(ctx context.Context, in StartTaskInput) (string, error) {
	taskID := strings.TrimSpace(in.TaskID)
	if !s.opts.Enabled || taskID == "" {
		return "", nil
	}
	now := in.StartedAt
	if now.IsZero() {
		now = time.Now()
	}
	po := model.AgentTask{
		TaskID:              clipStr(taskID, 32),
		ConversationID:      clipStr(in.ConversationID, 32),
		SessionID:           clipStr(in.SessionID, 32),
		CustomerID:          clipStr(in.CustomerID, 32),
		GenerationID:        clipStr(in.GenerationID, 64),
		SourceMessageID:     clipStr(in.SourceMessageID, 32),
		Status:              TaskRunning,
		UserVisible:         0,
		CompensationScanned: 0,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := s.db.WithContext(ctx).Create(&po).Error; err != nil {
		if !duplicateKey(s.db, err) {
			return "", err
		}
		var existed model.AgentTask
		if findErr := s.db.WithContext(ctx).Where("task_id = ?", po.TaskID).First(&existed).Error; findErr == nil {
			return existed.TaskID, nil
		}
		return "", err
	}
	return po.TaskID, nil
}

// FinishTask 将 Agent 任务头更新为终态（SUCCEEDED / FAILED / ABANDONED）。
func (s *Service) FinishTask(ctx context.Context, taskID, status string) error {
	taskID = strings.TrimSpace(taskID)
	if !s.opts.Enabled || taskID == "" {
		return nil
	}
	terminal := strings.ToUpper(strings.TrimSpace(status))
	switch terminal {
	case TaskSucceeded, TaskFailed, TaskAbandoned:
	default:
		terminal = TaskFailed
	}
	now := time.Now()
	return s.db.WithContext(ctx).Model(&model.AgentTask{}).
		Where("task_id = ?", taskID).
		Updates(map[string]any{
			"status":      terminal,
			"finished_at": now,
			"updated_at":  now,
		}).Error
}

// MarkUserVisible 标记该轮 Agent 回复已正式落库对客户可见，同时将尚未执行的待补偿操作转为人工确认，杜绝撤回用户已见结果。
func (s *Service) MarkUserVisible(ctx context.Context, taskID string) error {
	taskID = strings.TrimSpace(taskID)
	if !s.opts.Enabled || taskID == "" {
		return nil
	}
	now := time.Now()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.AgentTask{}).
			Where("task_id = ?", taskID).
			Updates(map[string]any{
				"user_visible": int8(1),
				"updated_at":   now,
			}).Error; err != nil {
			return err
		}
		return tx.Model(&model.AgentOperation{}).
			Where("task_id = ? AND compensation_status IN ?", taskID, []string{CompPending, CompFailed}).
			Updates(map[string]any{
				"compensation_status": CompManual,
				"error_code":          "USER_VISIBLE",
				"updated_at":          now,
			}).Error
	})
}
