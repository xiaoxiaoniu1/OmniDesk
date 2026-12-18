package agentgov

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	TaskRunning   = "RUNNING"
	TaskSucceeded = "SUCCEEDED"
	TaskFailed    = "FAILED"
	TaskAbandoned = "ABANDONED"

	OpPending   = "PENDING"
	OpSuccess   = "SUCCESS"
	OpFailed    = "FAILED"
	OpUnknown   = "UNKNOWN"
	OpManual    = "MANUAL"
	OpAbandoned = "ABANDONED"

	SideEffectReversible   = "REVERSIBLE"
	SideEffectIrreversible = "IRREVERSIBLE"

	CompNone         = "NONE"
	CompPending      = "PENDING"
	CompCompensating = "COMPENSATING"
	CompCompensated  = "COMPENSATED"
	CompFailed       = "FAILED"
	CompManual       = "MANUAL"

	ToolWorkOrderCreate = "cs_work_order_create"
	ToolWorkOrderCancel = "cs_work_order_cancel"
	ToolHumanHandoff    = "request_human_handoff"

	KindWorkOrderCreate = "WORK_ORDER_CREATE"
	KindWorkOrderUpdate = "WORK_ORDER_UPDATE"
	KindWorkOrderCancel = "WORK_ORDER_CANCEL"
	KindHumanHandoff    = "HUMAN_HANDOFF"

	DecisionExecute          = "EXECUTE"
	DecisionReplay           = "REPLAY"
	DecisionPendingReconcile = "PENDING_RECONCILE"

	maxOperationIDLen      = 128
	maxBusinessKeyLen      = 128
	maxArgumentsSummaryLen = 2000
)

// Options 控制 Agent 副作用治理（WAL、对账、孤儿副作用自动补偿、保留期清理）策略参数。
type Options struct {
	Enabled                bool
	ShadowOnly             bool
	CompensationEnabled    bool
	CompensationGrace      time.Duration
	LeaseDuration          time.Duration
	PendingStaleDuration   time.Duration
	ReconcileBackoff       time.Duration
	MaxAttempts            int
	BatchSize              int
	TaskRetentionDays      int
	OperationRetentionDays int
}

// Option 配置函数。
type Option func(*Options)

func WithEnabled(enabled bool) Option {
	return func(o *Options) { o.Enabled = enabled }
}

func WithCompensationEnabled(enabled bool) Option {
	return func(o *Options) { o.CompensationEnabled = enabled }
}

func WithCompensationGrace(d time.Duration) Option {
	return func(o *Options) { o.CompensationGrace = d }
}

func WithLeaseDuration(d time.Duration) Option {
	return func(o *Options) { o.LeaseDuration = d }
}

func WithPendingStaleDuration(d time.Duration) Option {
	return func(o *Options) { o.PendingStaleDuration = d }
}

func WithReconcileBackoff(d time.Duration) Option {
	return func(o *Options) { o.ReconcileBackoff = d }
}

func WithMaxAttempts(n int) Option {
	return func(o *Options) { o.MaxAttempts = n }
}

func WithRetentionDays(taskDays, opDays int) Option {
	return func(o *Options) {
		o.TaskRetentionDays = taskDays
		o.OperationRetentionDays = opDays
	}
}

func defaultOptions() Options {
	return Options{
		Enabled:                true,
		ShadowOnly:             false,
		CompensationEnabled:    true,
		CompensationGrace:      10 * time.Second,
		LeaseDuration:          30 * time.Second,
		PendingStaleDuration:   60 * time.Second,
		ReconcileBackoff:       5 * time.Second,
		MaxAttempts:            5,
		BatchSize:              50,
		TaskRetentionDays:      30,
		OperationRetentionDays: 30,
	}
}

// Service 实现 Agent 任务头与工具副作用操作 WAL 日志、对账及自动回滚补偿。
type Service struct {
	db        *gorm.DB
	ticketSvc *ticket.Service
	opts      Options
}

// NewService 构造 Agent 副作用治理服务。
func NewService(db *gorm.DB, ticketSvc *ticket.Service, opts ...Option) *Service {
	cfg := defaultOptions()
	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 30 * time.Second
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 5
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 50
	}
	return &Service{
		db:        db,
		ticketSvc: ticketSvc,
		opts:      cfg,
	}
}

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
		// 重复 task_id 幂等返回已有 taskID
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
			Where("task_id = ? AND compensation_status = ?", taskID, CompPending).
			Updates(map[string]any{
				"compensation_status": CompManual,
				"error_code":          "USER_VISIBLE",
				"updated_at":          now,
			}).Error
	})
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

	if err := s.db.WithContext(ctx).Create(&po).Error; err == nil {
		return &OperationAdmission{
			Decision:    DecisionExecute,
			OperationID: opID,
		}, nil
	}

	// 唯一键冲突：读取存量 WAL 行按状态机决策
	var existing model.AgentOperation
	if findErr := s.db.WithContext(ctx).Where("operation_id = ?", opID).First(&existing).Error; findErr != nil {
		return nil, findErr
	}

	switch existing.Status {
	case OpSuccess:
		return &OperationAdmission{
			Decision:    DecisionReplay,
			OperationID: opID,
			Existing:    &existing,
		}, nil
	case OpFailed:
		if !cmd.Retryable {
			return &OperationAdmission{
				Decision:    DecisionReplay,
				OperationID: opID,
				Existing:    &existing,
			}, nil
		}
		res := s.db.WithContext(ctx).Model(&model.AgentOperation{}).
			Where("operation_id = ? AND status = ?", opID, OpFailed).
			Updates(map[string]any{
				"status":      OpPending,
				"attempts":    gorm.Expr("attempts + 1"),
				"error_code":  "",
				"lease_until": nil,
				"updated_at":  now,
			})
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected == 1 {
			return &OperationAdmission{
				Decision:    DecisionExecute,
				OperationID: opID,
			}, nil
		}
		return &OperationAdmission{
			Decision:    DecisionPendingReconcile,
			OperationID: opID,
			Existing:    &existing,
		}, nil
	default:
		// PENDING / UNKNOWN / MANUAL / ABANDONED 禁止盲目重入，避免产生双份副作用
		return &OperationAdmission{
			Decision:    DecisionPendingReconcile,
			OperationID: opID,
			Existing:    &existing,
		}, nil
	}
}

// MarkOperationSuccess 回写工具副作用执行成功终态与可重放 Observation。
func (s *Service) MarkOperationSuccess(ctx context.Context, operationID, observation, resultStatus, externalRef string) error {
	if !s.opts.Enabled || strings.TrimSpace(operationID) == "" {
		return nil
	}
	opID := NormalizeOperationID(operationID)
	now := time.Now()
	return s.db.WithContext(ctx).Model(&model.AgentOperation{}).
		Where("operation_id = ?", opID).
		Updates(map[string]any{
			"status":             OpSuccess,
			"result_observation": observation,
			"result_status":      clipStr(resultStatus, 32),
			"external_ref":       clipStr(externalRef, 64),
			"error_code":         "",
			"lease_until":        nil,
			"updated_at":         now,
		}).Error
}

// MarkOperationFailed 回写工具明确未产生副作用的失败终态（如参数校验拒绝、短窗重复拦截）。
func (s *Service) MarkOperationFailed(ctx context.Context, operationID, errorCode, observation string) error {
	if !s.opts.Enabled || strings.TrimSpace(operationID) == "" {
		return nil
	}
	opID := NormalizeOperationID(operationID)
	now := time.Now()
	return s.db.WithContext(ctx).Model(&model.AgentOperation{}).
		Where("operation_id = ?", opID).
		Updates(map[string]any{
			"status":             OpFailed,
			"error_code":         clipStr(errorCode, 64),
			"result_observation": observation,
			"next_retry_at":      now.Add(s.opts.ReconcileBackoff),
			"lease_until":        nil,
			"updated_at":         now,
		}).Error
}

// MarkOperationUnknown 回写结果未决状态（如数据库超时），交由后台对账器向业务表核实。
func (s *Service) MarkOperationUnknown(ctx context.Context, operationID, errorCode, observation string) error {
	if !s.opts.Enabled || strings.TrimSpace(operationID) == "" {
		return nil
	}
	opID := NormalizeOperationID(operationID)
	now := time.Now()
	return s.db.WithContext(ctx).Model(&model.AgentOperation{}).
		Where("operation_id = ?", opID).
		Updates(map[string]any{
			"status":             OpUnknown,
			"error_code":         clipStr(errorCode, 64),
			"result_observation": observation,
			"next_retry_at":      now.Add(s.opts.ReconcileBackoff),
			"lease_until":        nil,
			"updated_at":         now,
		}).Error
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
	err := s.db.WithContext(ctx).
		Where("task_id = ?", strings.TrimSpace(taskID)).
		Order("step_no ASC, id ASC").
		Find(&rows).Error
	return rows, err
}

// ReconcileDueOperations 扫描 UNKNOWN 及超时滞留的 PENDING 操作，向工单/会话真实表对账，绝不重放工具。
func (s *Service) ReconcileDueOperations(ctx context.Context) (int, error) {
	if !s.opts.Enabled || s.opts.ShadowOnly {
		return 0, nil
	}
	now := time.Now()
	staleBefore := now.Add(-s.opts.PendingStaleDuration)

	var candidates []model.AgentOperation
	err := s.db.WithContext(ctx).
		Where("((status = ? AND next_retry_at <= ?) OR (status = ? AND created_at <= ?)) AND (lease_until IS NULL OR lease_until < ?)",
			OpUnknown, now, OpPending, staleBefore, now).
		Order("next_retry_at ASC, id ASC").
		Limit(s.opts.BatchSize).
		Find(&candidates).Error
	if err != nil {
		return 0, err
	}

	processed := 0
	for i := range candidates {
		op := candidates[i]
		leaseUntil := now.Add(s.opts.LeaseDuration)
		claim := s.db.WithContext(ctx).Model(&model.AgentOperation{}).
			Where("operation_id = ? AND status IN ? AND (lease_until IS NULL OR lease_until < ?)",
				op.OperationID, []string{OpUnknown, OpPending}, now).
			Updates(map[string]any{
				"status":      OpUnknown,
				"lease_until": leaseUntil,
				"attempts":    op.Attempts + 1,
				"updated_at":  now,
			})
		if claim.Error != nil || claim.RowsAffected == 0 {
			continue
		}
		op.Attempts++
		processed++

		reconciledStatus, extRef, resultStatus, errCode := s.reconcileSingle(ctx, &op)
		switch reconciledStatus {
		case OpSuccess:
			_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
				Where("operation_id = ?", op.OperationID).
				Updates(map[string]any{
					"status":        OpSuccess,
					"result_status": resultStatus,
					"external_ref":  extRef,
					"error_code":    "",
					"lease_until":   nil,
					"updated_at":    now,
				}).Error
			s.decideCompensationAfterReconcile(ctx, &op, now)
		case OpFailed:
			_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
				Where("operation_id = ?", op.OperationID).
				Updates(map[string]any{
					"status":        OpFailed,
					"error_code":    errCode,
					"next_retry_at": now.Add(s.opts.ReconcileBackoff),
					"lease_until":   nil,
					"updated_at":    now,
				}).Error
		default:
			if op.Attempts >= s.opts.MaxAttempts {
				_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
					Where("operation_id = ?", op.OperationID).
					Updates(map[string]any{
						"status":      OpManual,
						"error_code":  nonEmpty(errCode, "RECONCILE_EXHAUSTED"),
						"lease_until": nil,
						"updated_at":  now,
					}).Error
			} else {
				_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
					Where("operation_id = ?", op.OperationID).
					Updates(map[string]any{
						"status":        OpUnknown,
						"error_code":    errCode,
						"next_retry_at": now.Add(s.opts.ReconcileBackoff),
						"lease_until":   nil,
						"updated_at":    now,
					}).Error
			}
		}
	}
	return processed, nil
}

func (s *Service) reconcileSingle(ctx context.Context, op *model.AgentOperation) (status, extRef, resultStatus, errCode string) {
	switch op.OperationKind {
	case KindWorkOrderCreate:
		if s.ticketSvc == nil {
			return OpUnknown, "", "", "NO_TICKET_SERVICE"
		}
		if id, ok := parsePositiveLong(op.ExternalRef); ok {
			if view, err := s.ticketSvc.FindForReconcileByID(ctx, op.CustomerID, id); err == nil && view != nil {
				return OpSuccess, strconv.FormatInt(view.WorkOrderID, 10), "CREATED", ""
			}
		}
		sceneCode := extractSceneFromBusinessKey(op.BusinessKey)
		view, err := s.ticketSvc.FindForReconcileByKey(ctx, op.BusinessKey, op.CustomerID, op.SourceMessageID, sceneCode)
		if err != nil {
			return OpUnknown, "", "", "RECONCILE_DB_ERROR"
		}
		if view != nil {
			return OpSuccess, strconv.FormatInt(view.WorkOrderID, 10), "CREATED", ""
		}
		if s.isTaskFinished(ctx, op.TaskID) {
			return OpFailed, "", "", "WORK_ORDER_NOT_LANDED"
		}
		return OpUnknown, "", "", "WORK_ORDER_NOT_FOUND_YET"

	case KindWorkOrderCancel:
		if s.ticketSvc == nil {
			return OpUnknown, "", "", "NO_TICKET_SERVICE"
		}
		targetID, ok := parsePositiveLong(op.ExternalRef)
		if !ok {
			targetID, ok = parsePositiveLong(strings.TrimPrefix(op.BusinessKey, "wo:"))
		}
		if ok {
			if view, err := s.ticketSvc.FindForReconcileByID(ctx, op.CustomerID, targetID); err == nil && view != nil {
				if strings.EqualFold(view.Status, string(ticket.StatusCancelled)) {
					return OpSuccess, strconv.FormatInt(view.WorkOrderID, 10), "CANCELLED", ""
				}
				if s.isTaskFinished(ctx, op.TaskID) {
					return OpFailed, "", "", "CANCEL_NOT_APPLIED"
				}
			}
		}
		return OpUnknown, "", "", "CANCEL_UNCONFIRMED"

	case KindHumanHandoff:
		if op.ConversationID != "" {
			var sess model.IMSession
			err := s.db.WithContext(ctx).
				Where("conversation_id = ? AND status = 'OPEN'", op.ConversationID).
				Order("id DESC").
				First(&sess).Error
			if err == nil && (sess.Mode == "QUEUEING" || sess.Mode == "HUMAN_AGENT") {
				return OpSuccess, sess.SessionID, sess.Mode, ""
			}
		}
		if s.isTaskFinished(ctx, op.TaskID) {
			return OpFailed, "", "", "HANDOFF_NOT_APPLIED"
		}
		return OpUnknown, "", "", "HANDOFF_UNCONFIRMED"

	default:
		return OpUnknown, "", "", "UNSUPPORTED_RECONCILE_KIND"
	}
}

func (s *Service) isTaskFinished(ctx context.Context, taskID string) bool {
	if strings.TrimSpace(taskID) == "" {
		return false
	}
	var task model.AgentTask
	if err := s.db.WithContext(ctx).Where("task_id = ?", taskID).First(&task).Error; err != nil {
		return false
	}
	return task.Status == TaskSucceeded || task.Status == TaskFailed || task.Status == TaskAbandoned
}

func (s *Service) decideCompensationAfterReconcile(ctx context.Context, op *model.AgentOperation, now time.Time) {
	if !s.opts.CompensationEnabled || strings.TrimSpace(op.TaskID) == "" {
		return
	}
	var task model.AgentTask
	if err := s.db.WithContext(ctx).Where("task_id = ?", op.TaskID).First(&task).Error; err != nil {
		return
	}
	if (task.Status != TaskFailed && task.Status != TaskAbandoned) || task.UserVisible == 1 {
		return
	}
	deadline := now.Add(-s.opts.CompensationGrace)
	if task.FinishedAt == nil || task.FinishedAt.After(deadline) {
		return
	}
	if op.SideEffectLevel == SideEffectReversible && op.OperationKind == KindWorkOrderCreate {
		_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
			Where("operation_id = ? AND compensation_status = ?", op.OperationID, CompNone).
			Updates(map[string]any{
				"compensation_status": CompPending,
				"next_retry_at":       now,
				"updated_at":          now,
			}).Error
	} else {
		_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
			Where("operation_id = ? AND compensation_status = ?", op.OperationID, CompNone).
			Updates(map[string]any{
				"compensation_status": CompManual,
				"error_code":          "IRREVERSIBLE",
				"updated_at":          now,
			}).Error
	}
}

// CompensateDueTasks 扫描失败/放弃且未对用户展示（user_visible == 0）、已过宽限期的任务，逆序自动撤销可逆副作用。
func (s *Service) CompensateDueTasks(ctx context.Context) (int, error) {
	if !s.opts.Enabled || s.opts.ShadowOnly || !s.opts.CompensationEnabled {
		return 0, nil
	}
	now := time.Now()
	if err := s.enqueueDueTasks(ctx, now); err != nil {
		return 0, err
	}
	return s.executeDueCompensations(ctx, now)
}

func (s *Service) enqueueDueTasks(ctx context.Context, now time.Time) error {
	deadline := now.Add(-s.opts.CompensationGrace)
	var tasks []model.AgentTask
	err := s.db.WithContext(ctx).
		Where("status IN ? AND user_visible = 0 AND compensation_scanned = 0 AND finished_at IS NOT NULL AND finished_at <= ?",
			[]string{TaskFailed, TaskAbandoned}, deadline).
		Order("finished_at ASC, id ASC").
		Limit(s.opts.BatchSize).
		Find(&tasks).Error
	if err != nil {
		return err
	}

	for _, task := range tasks {
		claim := s.db.WithContext(ctx).Model(&model.AgentTask{}).
			Where("task_id = ? AND compensation_scanned = 0 AND user_visible = 0", task.TaskID).
			Updates(map[string]any{
				"compensation_scanned": int8(1),
				"updated_at":           now,
			})
		if claim.Error != nil || claim.RowsAffected == 0 {
			continue
		}

		// 可逆的新建 Bug 工单置为待自动补偿
		_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
			Where("task_id = ? AND status = ? AND compensation_status = ? AND side_effect_level = ? AND operation_kind = ?",
				task.TaskID, OpSuccess, CompNone, SideEffectReversible, KindWorkOrderCreate).
			Updates(map[string]any{
				"compensation_status": CompPending,
				"next_retry_at":       now,
				"updated_at":          now,
			}).Error

		// 不可逆副作用（发票工单、Bug 更新/取消、转人工）置为 MANUAL 提示人工核查
		_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
			Where("task_id = ? AND status = ? AND compensation_status = ? AND (side_effect_level != ? OR operation_kind != ?)",
				task.TaskID, OpSuccess, CompNone, SideEffectReversible, KindWorkOrderCreate).
			Updates(map[string]any{
				"compensation_status": CompManual,
				"updated_at":          now,
			}).Error
	}
	return nil
}

func (s *Service) executeDueCompensations(ctx context.Context, now time.Time) (int, error) {
	var dueOps []model.AgentOperation
	err := s.db.WithContext(ctx).
		Where("compensation_status IN ? AND next_retry_at <= ? AND (lease_until IS NULL OR lease_until < ?)",
			[]string{CompPending, CompFailed}, now, now).
		Order("created_at DESC, id DESC").
		Limit(s.opts.BatchSize).
		Find(&dueOps).Error
	if err != nil {
		return 0, err
	}

	compensatedCount := 0
	for i := range dueOps {
		op := dueOps[i]
		// 再次复核所属任务未对用户可见
		if op.TaskID != "" {
			var task model.AgentTask
			if err := s.db.WithContext(ctx).Where("task_id = ?", op.TaskID).First(&task).Error; err == nil && task.UserVisible == 1 {
				_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
					Where("operation_id = ?", op.OperationID).
					Updates(map[string]any{
						"compensation_status": CompManual,
						"error_code":          "USER_VISIBLE",
						"lease_until":         nil,
						"updated_at":          now,
					}).Error
				continue
			}
		}

		leaseUntil := now.Add(s.opts.LeaseDuration)
		claim := s.db.WithContext(ctx).Model(&model.AgentOperation{}).
			Where("operation_id = ? AND compensation_status IN ? AND (lease_until IS NULL OR lease_until < ?)",
				op.OperationID, []string{CompPending, CompFailed}, now).
			Updates(map[string]any{
				"compensation_status": CompCompensating,
				"lease_until":         leaseUntil,
				"attempts":            op.Attempts + 1,
				"updated_at":          now,
			})
		if claim.Error != nil || claim.RowsAffected == 0 {
			continue
		}
		op.Attempts++

		compStatus, errCode := s.compensateSingle(ctx, &op)
		switch compStatus {
		case CompCompensated:
			compensatedCount++
			_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
				Where("operation_id = ?", op.OperationID).
				Updates(map[string]any{
					"compensation_status": CompCompensated,
					"error_code":          "",
					"lease_until":         nil,
					"updated_at":          now,
				}).Error
			logger.L().Info("Agent 孤儿副作用自动补偿完成",
				zap.String("operationId", op.OperationID),
				zap.String("taskId", op.TaskID),
				zap.String("externalRef", op.ExternalRef),
			)
		case CompManual:
			_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
				Where("operation_id = ?", op.OperationID).
				Updates(map[string]any{
					"compensation_status": CompManual,
					"error_code":          errCode,
					"lease_until":         nil,
					"updated_at":          now,
				}).Error
		default:
			if op.Attempts >= s.opts.MaxAttempts {
				_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
					Where("operation_id = ?", op.OperationID).
					Updates(map[string]any{
						"compensation_status": CompManual,
						"error_code":          nonEmpty(errCode, "COMPENSATION_EXHAUSTED"),
						"lease_until":         nil,
						"updated_at":          now,
					}).Error
			} else {
				_ = s.db.WithContext(ctx).Model(&model.AgentOperation{}).
					Where("operation_id = ?", op.OperationID).
					Updates(map[string]any{
						"compensation_status": CompFailed,
						"error_code":          errCode,
						"next_retry_at":       now.Add(s.opts.ReconcileBackoff),
						"lease_until":         nil,
						"updated_at":          now,
					}).Error
			}
		}
	}
	return compensatedCount, nil
}

func (s *Service) compensateSingle(ctx context.Context, op *model.AgentOperation) (compStatus, errCode string) {
	if op.SideEffectLevel != SideEffectReversible || op.OperationKind != KindWorkOrderCreate || op.ToolName != ToolWorkOrderCreate {
		return CompManual, "IRREVERSIBLE"
	}
	if s.ticketSvc == nil {
		return CompFailed, "NO_TICKET_SERVICE"
	}

	workOrderID, ok := parsePositiveLong(op.ExternalRef)
	if !ok {
		sceneCode := extractSceneFromBusinessKey(op.BusinessKey)
		view, err := s.ticketSvc.FindForReconcileByKey(ctx, op.BusinessKey, op.CustomerID, op.SourceMessageID, sceneCode)
		if err != nil {
			return CompFailed, "RECONCILE_Lookup_FAILED"
		}
		if view != nil {
			workOrderID = view.WorkOrderID
			ok = workOrderID > 0
		}
	}
	if !ok {
		return CompManual, "TARGET_NOT_FOUND"
	}

	res, err := s.ticketSvc.CancelForAgentRollback(ctx, op.CustomerID, workOrderID, op.TaskID, "agent rollback")
	if err != nil {
		return CompFailed, "ROLLBACK_DB_ERROR"
	}
	if res.OK && res.Status == "CANCELLED" {
		return CompCompensated, ""
	}
	if res.Status == "CLOSED" {
		return CompManual, nonEmpty(res.ErrorCode, "ORDER_ALREADY_CLOSED")
	}
	if res.Status == "NOT_FOUND" || res.Status == "FORBIDDEN" {
		return CompManual, nonEmpty(res.ErrorCode, "FORBIDDEN_OR_NOT_FOUND")
	}
	return CompFailed, nonEmpty(res.ErrorCode, "CANCEL_FAILED")
}

// CleanupExpired 按保留期分批清理已终结的 agent_task 与 agent_operation 记录（兼容 MySQL 与 SQLite）。
func (s *Service) CleanupExpired(ctx context.Context) (int, error) {
	if !s.opts.Enabled {
		return 0, nil
	}
	const batchSize = 500
	const maxBatches = 10

	now := time.Now()
	taskCutoff := now.AddDate(0, 0, -maxInt(1, s.opts.TaskRetentionDays))
	opCutoff := now.AddDate(0, 0, -maxInt(1, s.opts.OperationRetentionDays))

	totalDeleted := 0
	for i := 0; i < maxBatches; i++ {
		var taskIDs []int64
		if err := s.db.WithContext(ctx).Model(&model.AgentTask{}).
			Where("status != ? AND updated_at < ?", TaskRunning, taskCutoff).
			Order("id ASC").
			Limit(batchSize).
			Pluck("id", &taskIDs).Error; err != nil {
			return totalDeleted, err
		}
		if len(taskIDs) > 0 {
			res := s.db.WithContext(ctx).Where("id IN ?", taskIDs).Delete(&model.AgentTask{})
			if res.Error != nil {
				return totalDeleted, res.Error
			}
			totalDeleted += int(res.RowsAffected)
		}

		var opIDs []int64
		if err := s.db.WithContext(ctx).Model(&model.AgentOperation{}).
			Where("status NOT IN ? AND compensation_status NOT IN ? AND updated_at < ?",
				[]string{OpPending, OpUnknown},
				[]string{CompPending, CompCompensating, CompFailed},
				opCutoff).
			Order("id ASC").
			Limit(batchSize).
			Pluck("id", &opIDs).Error; err != nil {
			return totalDeleted, err
		}
		if len(opIDs) > 0 {
			res := s.db.WithContext(ctx).Where("id IN ?", opIDs).Delete(&model.AgentOperation{})
			if res.Error != nil {
				return totalDeleted, res.Error
			}
			totalDeleted += int(res.RowsAffected)
		}

		if len(taskIDs) < batchSize && len(opIDs) < batchSize {
			break
		}
	}
	return totalDeleted, nil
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
	ops, err := s.ListOperationsByTask(ctx, taskID)
	if err != nil {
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

// NormalizeOperationID 将超长 operationId 压缩为“前缀 + SHA256 短指纹”，避免截断碰撞。
func NormalizeOperationID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= maxOperationIDLen {
		return trimmed
	}
	digest := DigestHex(trimmed)
	suffix := ":" + digest[:12]
	prefixLen := maxOperationIDLen - len(suffix)
	return fmt.Sprintf("%s%s", trimmed[:prefixLen], suffix)
}

// DigestHex 计算输入字符串的 SHA-256 十六进制摘要。
func DigestHex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func extractSceneFromBusinessKey(key string) string {
	trimmed := strings.TrimSpace(key)
	idx := strings.LastIndexByte(trimmed, ':')
	if idx <= 0 || idx >= len(trimmed)-1 {
		return ""
	}
	return trimmed[idx+1:]
}

func parsePositiveLong(raw string) (int64, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	return n, err == nil && n > 0
}

func clipStr(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
