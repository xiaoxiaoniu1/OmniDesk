package sysconfig

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	welcomeConfigKey = "welcome"
	dialogConfigKey  = "dialog"

	MaxWelcomeLength = 2000

	DefaultWelcomeMessage = "您好，欢迎使用飞书智能客服！我可以为您解答飞书消息沟通、云文档协作、日历与视频会议、多维表格、审批流程等产品使用与账号配置问题。" +
		"请直接输入您的问题或点击下方常见问题，如需人工协助也可随时转接人工客服。"

	AgentDefaultHours = 13
	HumanDefaultHours = 24
	MaxSessionHours   = 8760
)

// 编译期断言实现 port.SysConfigReader。
var _ port.SysConfigReader = (*Service)(nil)

// WelcomeConfig 表示欢迎语配置状态。
type WelcomeConfig struct {
	WelcomeMessage          *string
	EffectiveWelcomeMessage string
	DefaultWelcomeMessage   string
	UsingDefault            bool
	UpdatedBy               *string
	UpdatedAt               *time.Time
}

// DialogConfig 表示智能助手与人工客服两类小会话生命周期配置。
type DialogConfig struct {
	AgentSessionTTLHours *int
	HumanSessionTTLHours *int
	AgentEffectiveHours  int
	HumanEffectiveHours  int
	AgentDefaultHours    int
	HumanDefaultHours    int
}

// Service 管理欢迎语配置与对话生命周期配置，并实现 port.SysConfigReader。
type Service struct {
	db *gorm.DB
}

// NewService 创建系统配置服务。
func NewService(db *gorm.DB) *Service {
	return &Service{db: db}
}

// GetWelcomeMessage 返回当前对客户生效的欢迎语（未配置或空时回退系统默认），实现 port.SysConfigReader。
func (s *Service) GetWelcomeMessage(ctx context.Context) string {
	cfg, err := s.GetWelcome(ctx)
	if err != nil || cfg == nil {
		return DefaultWelcomeMessage
	}
	return cfg.EffectiveWelcomeMessage
}

// GetDialogTTLHours 返回当前生效的智能助手与人工会话生命周期小时数，实现 port.SysConfigReader。
func (s *Service) GetDialogTTLHours(ctx context.Context) (agentHours int, humanHours int) {
	cfg, err := s.GetDialog(ctx)
	if err != nil || cfg == nil {
		return AgentDefaultHours, HumanDefaultHours
	}
	return cfg.AgentEffectiveHours, cfg.HumanEffectiveHours
}

// GetWelcome 查询后台欢迎语配置详情。
func (s *Service) GetWelcome(ctx context.Context) (*WelcomeConfig, error) {
	var row model.IMWelcomeConfig
	err := s.db.WithContext(ctx).
		Where("config_key = ?", welcomeConfigKey).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return toWelcomeConfig(nil), nil
	}
	if err != nil {
		return nil, errcode.Internal("读取欢迎语配置失败")
	}
	return toWelcomeConfig(&row), nil
}

// SaveWelcome 保存或清空（恢复默认）欢迎语配置。
func (s *Service) SaveWelcome(ctx context.Context, rawMessage *string, operatorID string) (*WelcomeConfig, error) {
	normalized, err := normalizeWelcomeForSave(rawMessage)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	op := strings.TrimSpace(operatorID)
	var opPtr *string
	if op != "" {
		opPtr = &op
	}

	row := model.IMWelcomeConfig{
		ConfigKey:      welcomeConfigKey,
		WelcomeMessage: normalized,
		UpdatedBy:      opPtr,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	err = s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "config_key"}},
		DoUpdates: clause.Assignments(map[string]any{
			"welcome_message": normalized,
			"updated_by":      opPtr,
			"updated_at":      now,
		}),
	}).Create(&row).Error
	if err != nil {
		return nil, errcode.Internal("保存欢迎语配置失败")
	}

	logger.L().Info("欢迎语配置已保存",
		zap.Bool("usingDefault", normalized == nil),
		zap.String("operatorId", op),
	)
	return toWelcomeConfig(&row), nil
}

// GetDialog 查询对话小会话生命周期配置。
func (s *Service) GetDialog(ctx context.Context) (*DialogConfig, error) {
	var row model.IMDialogConfig
	err := s.db.WithContext(ctx).
		Where("config_key = ?", dialogConfigKey).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return toDialogConfig(nil, nil), nil
	}
	if err != nil {
		return nil, errcode.Internal("读取对话配置失败")
	}
	return toDialogConfig(row.AgentSessionTTLHours, row.HumanSessionTTLHours), nil
}

// SaveDialog 分别保存智能助手与人工小会话生命周期小时数（传 nil 表示该侧恢复默认）。
func (s *Service) SaveDialog(ctx context.Context, agentHours, humanHours *int, operatorID string) (*DialogConfig, error) {
	if err := validateSavableHours(agentHours, "智能助手小会话生命周期"); err != nil {
		return nil, err
	}
	if err := validateSavableHours(humanHours, "人工小会话生命周期"); err != nil {
		return nil, err
	}
	now := time.Now()
	op := strings.TrimSpace(operatorID)
	var opPtr *string
	if op != "" {
		opPtr = &op
	}

	row := model.IMDialogConfig{
		ConfigKey:            dialogConfigKey,
		AgentSessionTTLHours: agentHours,
		HumanSessionTTLHours: humanHours,
		UpdatedBy:            opPtr,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "config_key"}},
		DoUpdates: clause.Assignments(map[string]any{
			"agent_session_ttl_hours": agentHours,
			"human_session_ttl_hours": humanHours,
			"updated_by":              opPtr,
			"updated_at":              now,
		}),
	}).Create(&row).Error
	if err != nil {
		return nil, errcode.Internal("保存对话配置失败")
	}

	logger.L().Info("对话配置已保存",
		zap.Any("agentHours", agentHours),
		zap.Any("humanHours", humanHours),
		zap.String("operatorId", op),
	)
	return toDialogConfig(agentHours, humanHours), nil
}

func normalizeWelcomeForSave(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(trimmed) > MaxWelcomeLength {
		return nil, errcode.IllegalParam(fmt.Sprintf("欢迎语不能超过 %d 个字符", MaxWelcomeLength))
	}
	return &trimmed, nil
}

func effectiveWelcome(stored *string) string {
	if stored == nil {
		return DefaultWelcomeMessage
	}
	trimmed := strings.TrimSpace(*stored)
	if trimmed == "" {
		return DefaultWelcomeMessage
	}
	return trimmed
}

func toWelcomeConfig(row *model.IMWelcomeConfig) *WelcomeConfig {
	if row == nil {
		return &WelcomeConfig{
			WelcomeMessage:          nil,
			EffectiveWelcomeMessage: DefaultWelcomeMessage,
			DefaultWelcomeMessage:   DefaultWelcomeMessage,
			UsingDefault:            true,
			UpdatedBy:               nil,
			UpdatedAt:               nil,
		}
	}
	var stored *string
	if row.WelcomeMessage != nil {
		if trimmed := strings.TrimSpace(*row.WelcomeMessage); trimmed != "" {
			stored = &trimmed
		}
	}
	updatedAt := row.UpdatedAt
	var updatedAtPtr *time.Time
	if !updatedAt.IsZero() {
		updatedAtPtr = &updatedAt
	}
	return &WelcomeConfig{
		WelcomeMessage:          stored,
		EffectiveWelcomeMessage: effectiveWelcome(stored),
		DefaultWelcomeMessage:   DefaultWelcomeMessage,
		UsingDefault:            stored == nil,
		UpdatedBy:               row.UpdatedBy,
		UpdatedAt:               updatedAtPtr,
	}
}

func validateSavableHours(hours *int, label string) error {
	if hours == nil {
		return nil
	}
	if *hours < 1 || *hours > MaxSessionHours {
		return errcode.IllegalParam(fmt.Sprintf("%s必须是 1 到 %d 的整数小时", label, MaxSessionHours))
	}
	return nil
}

func effectiveHours(stored *int, fallback int) int {
	if stored == nil || *stored < 1 || *stored > MaxSessionHours {
		return fallback
	}
	return *stored
}

func toDialogConfig(agentStored, humanStored *int) *DialogConfig {
	return &DialogConfig{
		AgentSessionTTLHours: agentStored,
		HumanSessionTTLHours: humanStored,
		AgentEffectiveHours:  effectiveHours(agentStored, AgentDefaultHours),
		HumanEffectiveHours:  effectiveHours(humanStored, HumanDefaultHours),
		AgentDefaultHours:    AgentDefaultHours,
		HumanDefaultHours:    HumanDefaultHours,
	}
}
