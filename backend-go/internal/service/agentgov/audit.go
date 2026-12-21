package agentgov

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
)

// AdminOperationResponse 对应后台审计单条 Agent 操作 DTO（不含参数摘要与 Observation）。
type AdminOperationResponse struct {
	OperationID        string    `json:"operationId"`
	ToolName           string    `json:"toolName"`
	OperationKind      string    `json:"operationKind"`
	SideEffectLevel    string    `json:"sideEffectLevel"`
	Status             string    `json:"status"`
	ResultStatus       string    `json:"resultStatus"`
	ExternalRef        string    `json:"externalRef"`
	ErrorCode          string    `json:"errorCode"`
	CompensationStatus string    `json:"compensationStatus"`
	Attempts           int       `json:"attempts"`
	CreatedAt          time.Time `json:"createdAt"`
}

// AdminTaskDetailResponse 对应 GET /api/admin/agent/tasks 与 /api/admin/agent/tasks/:taskId 响应 DTO。
type AdminTaskDetailResponse struct {
	TaskID          string                   `json:"taskId"`
	ConversationID  string                   `json:"conversationId"`
	SessionID       string                   `json:"sessionId"`
	CustomerID      string                   `json:"customerId"`
	GenerationID    string                   `json:"generationId"`
	SourceMessageID string                   `json:"sourceMessageId"`
	Status          string                   `json:"status"`
	UserVisible     bool                     `json:"userVisible"`
	CreatedAt       time.Time                `json:"createdAt"`
	UpdatedAt       time.Time                `json:"updatedAt"`
	FinishedAt      *time.Time               `json:"finishedAt"`
	Operations      []AdminOperationResponse `json:"operations"`
}

// ListTasksBySession 对应 GET /api/admin/agent/tasks?sessionId=... 按小会话分页查询任务头。
func (s *Service) ListTasksBySession(ctx context.Context, sessionID string, pageNum, pageSize int) ([]AdminTaskDetailResponse, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return []AdminTaskDetailResponse{}, nil
	}
	if pageNum < 1 {
		pageNum = 1
	} else if pageNum > 100000 {
		pageNum = 100000
	}
	if pageSize < 1 {
		pageSize = 20
	} else if pageSize > 100 {
		pageSize = 100
	}
	offset := (pageNum - 1) * pageSize

	var rows []model.AgentTask
	if err := s.db.WithContext(ctx).
		Where("session_id = ?", sessionID).
		Order("created_at DESC, id DESC").
		Offset(offset).
		Limit(pageSize).
		Find(&rows).Error; err != nil {
		return nil, err
	}

	out := make([]AdminTaskDetailResponse, 0, len(rows))
	for i := range rows {
		out = append(out, toAdminTaskDTO(&rows[i], nil))
	}
	return out, nil
}

// GetTaskDetail 对应 GET /api/admin/agent/tasks/:taskId 查看单个任务及其全部操作日志。
func (s *Service) GetTaskDetail(ctx context.Context, taskID string) (*AdminTaskDetailResponse, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, errcode.IllegalParam("Agent 任务不存在")
	}
	var task model.AgentTask
	if err := s.db.WithContext(ctx).Where("task_id = ?", taskID).First(&task).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("Agent 任务不存在")
		}
		return nil, err
	}
	var ops []model.AgentOperation
	// 审计不读取工具输入及可能包含客户数据的原始响应。
	if err := taskOperations(s.db.WithContext(ctx), taskID).
		Select("operation_id", "tool_name", "operation_kind", "side_effect_level", "status",
			"result_status", "external_ref", "error_code", "compensation_status", "attempts", "created_at").
		Find(&ops).Error; err != nil {
		return nil, err
	}
	dto := toAdminTaskDTO(&task, ops)
	return &dto, nil
}

func toAdminTaskDTO(task *model.AgentTask, ops []model.AgentOperation) AdminTaskDetailResponse {
	opDTOs := make([]AdminOperationResponse, 0, len(ops))
	for _, op := range ops {
		opDTOs = append(opDTOs, AdminOperationResponse{
			OperationID:        op.OperationID,
			ToolName:           op.ToolName,
			OperationKind:      op.OperationKind,
			SideEffectLevel:    op.SideEffectLevel,
			Status:             op.Status,
			ResultStatus:       op.ResultStatus,
			ExternalRef:        op.ExternalRef,
			ErrorCode:          op.ErrorCode,
			CompensationStatus: op.CompensationStatus,
			Attempts:           op.Attempts,
			CreatedAt:          op.CreatedAt,
		})
	}
	return AdminTaskDetailResponse{
		TaskID:          task.TaskID,
		ConversationID:  task.ConversationID,
		SessionID:       task.SessionID,
		CustomerID:      task.CustomerID,
		GenerationID:    task.GenerationID,
		SourceMessageID: task.SourceMessageID,
		Status:          task.Status,
		UserVisible:     task.UserVisible == 1,
		CreatedAt:       task.CreatedAt,
		UpdatedAt:       task.UpdatedAt,
		FinishedAt:      task.FinishedAt,
		Operations:      opDTOs,
	}
}
