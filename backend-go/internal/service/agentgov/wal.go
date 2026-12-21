package agentgov

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

// BeginOperationInput 描述执行工具前预写 WAL 记录的入参。
type BeginOperationInput struct {
	OperationID      string
	TaskID           string
	ConversationID   string
	SessionID        string
	CustomerID       string
	GenerationID     string
	SourceMessageID  string
	StepNo           int
	ToolName         string
	OperationKind    string
	SideEffectLevel  string
	ArgumentsDigest  string
	ArgumentsSummary string
	BusinessKey      string
	Retryable        bool
}

// OperationAdmission 描述 WAL 准入判定结果（EXECUTE 放行执行、REPLAY 幂等重放、PENDING_RECONCILE 挂起阻断）。
type OperationAdmission struct {
	Decision    string
	OperationID string
	Existing    *model.AgentOperation
}

// BeginOperation 在执行任何写副作用工具前预写 PENDING WAL，或按既有状态返回幂等重放/对账阻断。
func (s *Service) BeginOperation(ctx context.Context, cmd BeginOperationInput) (*OperationAdmission, error) {
	if !s.opts.Enabled || strings.TrimSpace(cmd.OperationID) == "" {
		return &OperationAdmission{Decision: DecisionExecute, OperationID: ""}, nil
	}
	opID := NormalizeOperationID(cmd.OperationID)
	level := strings.ToUpper(strings.TrimSpace(cmd.SideEffectLevel))
	if level != SideEffectReversible {
		level = SideEffectIrreversible
	}
	digest := strings.TrimSpace(cmd.ArgumentsDigest)
	if digest == "" && cmd.ArgumentsSummary != "" {
		digest = DigestHex(cmd.ArgumentsSummary)
	}

	now := time.Now()
	po := model.AgentOperation{
		OperationID:        opID,
		TaskID:             clipStr(cmd.TaskID, 32),
		ConversationID:     clipStr(cmd.ConversationID, 32),
		SessionID:          clipStr(cmd.SessionID, 32),
		CustomerID:         clipStr(cmd.CustomerID, 32),
		GenerationID:       clipStr(cmd.GenerationID, 64),
		SourceMessageID:    clipStr(cmd.SourceMessageID, 32),
		StepNo:             cmd.StepNo,
		ToolName:           clipStr(cmd.ToolName, 64),
		OperationKind:      clipStr(cmd.OperationKind, 32),
		SideEffectLevel:    level,
		ArgumentsDigest:    clipStr(digest, 64),
		ArgumentsSummary:   clipStr(cmd.ArgumentsSummary, maxArgumentsSummaryLen),
		BusinessKey:        clipStr(cmd.BusinessKey, maxBusinessKeyLen),
		Status:             OpPending,
		ResultObservation:  "",
		ResultStatus:       "",
		ExternalRef:        "",
		ErrorCode:          "",
		CompensationStatus: CompNone,
		Attempts:           0,
		NextRetryAt:        now,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	db := s.db.WithContext(ctx)
	insertErr := db.Create(&po).Error
	if insertErr == nil {
		return &OperationAdmission{Decision: DecisionExecute, OperationID: opID}, nil
	}

	// 只有唯一键冲突允许重放，连接或写入错误不得被已有记录掩盖。
	if !duplicateKey(db, insertErr) {
		return nil, insertErr
	}
	var existing model.AgentOperation
	if err := db.Where("operation_id = ?", opID).First(&existing).Error; err != nil {
		return nil, err
	}
	admission := &OperationAdmission{Decision: DecisionPendingReconcile, OperationID: opID, Existing: &existing}
	switch existing.Status {
	case OpSuccess:
		admission.Decision = DecisionReplay
	case OpFailed:
		if !cmd.Retryable {
			admission.Decision = DecisionReplay
			break
		}
		result := db.Model(&model.AgentOperation{}).
			Where("id = ? AND status = ? AND attempts = ?", existing.ID, OpFailed, existing.Attempts).
			Updates(map[string]any{
				"status": OpPending, "attempts": gorm.Expr("attempts + 1"),
				"error_code": "", "lease_until": nil, "updated_at": now,
			})
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected == 1 {
			admission.Decision, admission.Existing = DecisionExecute, nil
		}
	}
	return admission, nil
}

// MarkOperationSuccess 回写工具副作用执行成功终态与可重放 Observation。
func (s *Service) MarkOperationSuccess(ctx context.Context, operationID, observation, resultStatus, externalRef string) error {
	return s.recordOutcome(ctx, operationID, OpSuccess, observation, "", resultStatus, externalRef)
}

// MarkOperationFailed 回写工具明确未产生副作用的失败终态（如参数校验拒绝、短窗重复拦截）。
func (s *Service) MarkOperationFailed(ctx context.Context, operationID, errorCode, observation string) error {
	return s.recordOutcome(ctx, operationID, OpFailed, observation, errorCode, "", "")
}

// MarkOperationUnknown 回写结果未决状态（如数据库超时），交由后台对账器向业务表核实。
func (s *Service) MarkOperationUnknown(ctx context.Context, operationID, errorCode, observation string) error {
	return s.recordOutcome(ctx, operationID, OpUnknown, observation, errorCode, "", "")
}

func (s *Service) recordOutcome(ctx context.Context, operationID, status, observation, code, resultStatus, ref string) error {
	id := NormalizeOperationID(operationID)
	if !s.opts.Enabled || id == "" {
		return nil
	}
	now := time.Now()
	updates := map[string]any{
		"status": status, "result_observation": observation, "error_code": clipStr(code, 64),
		"lease_until": nil, "updated_at": now,
	}
	db := s.db.WithContext(ctx)
	if status == OpSuccess {
		updates["result_status"], updates["external_ref"] = clipStr(resultStatus, 32), clipStr(ref, 64)
		return s.saveSuccess(db, id, nil, updates, now)
	}
	updates["next_retry_at"] = now.Add(s.opts.ReconcileBackoff)
	return unsettled(db, id).Updates(updates).Error
}

func duplicateKey(db *gorm.DB, err error) bool {
	if translator, ok := db.Dialector.(gorm.ErrorTranslator); ok {
		err = translator.Translate(err)
	}
	return errors.Is(err, gorm.ErrDuplicatedKey)
}

func unsettled(db *gorm.DB, id string) *gorm.DB {
	return db.Model(&model.AgentOperation{}).
		Where("operation_id = ? AND status IN ?", id, []string{OpPending, OpUnknown})
}

// GetOperation 查询单条 WAL 操作记录。
func (s *Service) GetOperation(ctx context.Context, operationID string) (*model.AgentOperation, error) {
	opID := NormalizeOperationID(strings.TrimSpace(operationID))
	if opID == "" {
		return nil, nil
	}
	var po model.AgentOperation
	err := s.db.WithContext(ctx).Where("operation_id = ?", opID).First(&po).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &po, nil
}

// ListOperationsByTask 按步骤顺序查询某个 Agent 任务的全部操作日志。
func (s *Service) ListOperationsByTask(ctx context.Context, taskID string) ([]model.AgentOperation, error) {
	if strings.TrimSpace(taskID) == "" {
		return []model.AgentOperation{}, nil
	}
	var rows []model.AgentOperation
	err := taskOperations(s.db.WithContext(ctx), strings.TrimSpace(taskID)).Find(&rows).Error
	return rows, err
}

func taskOperations(db *gorm.DB, taskID string) *gorm.DB {
	return db.Model(&model.AgentOperation{}).Where("task_id = ?", taskID).Order("step_no ASC, id ASC")
}
