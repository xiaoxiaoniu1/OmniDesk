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
	"golang.org/x/sync/singleflight"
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

// Service 按配置键合并并发读取。动态配置在不同实例间没有失效广播，只共享在途查询。
type Service struct {
	db    *gorm.DB
	reads singleflight.Group
}

func NewService(db *gorm.DB) *Service {
	return &Service{db: db}
}

// GetWelcomeMessage 返回当前对客户生效的欢迎语（未配置或空时回退系统默认），实现 port.SysConfigReader。
func (s *Service) GetWelcomeMessage(ctx context.Context) string {
	cfg, err := s.GetWelcome(ctx)
	if err != nil {
		return DefaultWelcomeMessage
	}
	return cfg.EffectiveWelcomeMessage
}

// GetDialogTTLHours 返回当前生效的智能助手与人工会话生命周期小时数，实现 port.SysConfigReader。
func (s *Service) GetDialogTTLHours(ctx context.Context) (agentHours int, humanHours int) {
	cfg, err := s.GetDialog(ctx)
	if err != nil {
		return AgentDefaultHours, HumanDefaultHours
	}
	return cfg.AgentEffectiveHours, cfg.HumanEffectiveHours
}

// GetWelcome 查询后台欢迎语配置详情。
func (s *Service) GetWelcome(ctx context.Context) (*WelcomeConfig, error) {
	row, err := readConfig[model.IMWelcomeConfig](ctx, s, welcomeConfigKey)
	if err != nil {
		return nil, errcode.Internal("读取欢迎语配置失败")
	}
	return toWelcomeConfig(row), nil
}

func (s *Service) SaveWelcome(ctx context.Context, rawMessage *string, operatorID string) (*WelcomeConfig, error) {
	var message *string
	if rawMessage != nil {
		message = nonBlank(*rawMessage)
	}
	if message != nil && utf8.RuneCountInString(*message) > MaxWelcomeLength {
		return nil, errcode.IllegalParam(fmt.Sprintf("欢迎语不能超过 %d 个字符", MaxWelcomeLength))
	}
	now := time.Now()
	row := model.IMWelcomeConfig{
		ConfigKey: welcomeConfigKey, WelcomeMessage: message, UpdatedBy: nonBlank(operatorID),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.save(ctx, row.ConfigKey, &row, "welcome_message"); err != nil {
		return nil, errcode.Internal("保存欢迎语配置失败")
	}
	logger.L().Info("欢迎语配置已保存", zap.Bool("usingDefault", message == nil), zap.String("operatorId", strings.TrimSpace(operatorID)))
	return toWelcomeConfig(row), nil
}

func (s *Service) GetDialog(ctx context.Context) (*DialogConfig, error) {
	row, err := readConfig[model.IMDialogConfig](ctx, s, dialogConfigKey)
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
	row := model.IMDialogConfig{
		ConfigKey: dialogConfigKey, AgentSessionTTLHours: agentHours, HumanSessionTTLHours: humanHours,
		UpdatedBy: nonBlank(operatorID), CreatedAt: now, UpdatedAt: now,
	}
	if err := s.save(ctx, row.ConfigKey, &row, "agent_session_ttl_hours", "human_session_ttl_hours"); err != nil {
		return nil, errcode.Internal("保存对话配置失败")
	}
	logger.L().Info("对话配置已保存", zap.Any("agentHours", agentHours), zap.Any("humanHours", humanHours), zap.String("operatorId", strings.TrimSpace(operatorID)))
	return toDialogConfig(agentHours, humanHours), nil
}

func readConfig[T model.IMWelcomeConfig | model.IMDialogConfig](ctx context.Context, s *Service, key string) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	wait := s.reads.DoChan(key, func() (any, error) {
		// 独立限制共享查询的时间，取消一个 IM 请求不影响其余等待者。
		query, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		var row T
		err := s.db.WithContext(query).Where("config_key = ?", key).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return zero, nil
		}
		return row, err
	})
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case result := <-wait:
		return result.Val.(T), result.Err
	}
}

func (s *Service) save(ctx context.Context, key string, row any, columns ...string) error {
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "config_key"}},
		DoUpdates: clause.AssignmentColumns(append(columns, "updated_by", "updated_at")),
	}).Create(row).Error
	if err == nil {
		// 提交后开始的请求不能加入提交前的查询。
		s.reads.Forget(key)
	}
	return err
}

func nonBlank(raw string) *string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	return &text
}

func copyValue[T any](v *T) *T {
	if v == nil {
		return nil
	}
	value := *v
	return &value
}

func toWelcomeConfig(row model.IMWelcomeConfig) *WelcomeConfig {
	cfg := &WelcomeConfig{
		DefaultWelcomeMessage: DefaultWelcomeMessage, EffectiveWelcomeMessage: DefaultWelcomeMessage,
		UsingDefault: true, UpdatedBy: copyValue(row.UpdatedBy),
	}
	if row.WelcomeMessage != nil {
		if message := nonBlank(*row.WelcomeMessage); message != nil {
			cfg.WelcomeMessage = message
			cfg.EffectiveWelcomeMessage = *message
			cfg.UsingDefault = false
		}
	}
	if !row.UpdatedAt.IsZero() {
		cfg.UpdatedAt = &row.UpdatedAt
	}
	return cfg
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
		AgentSessionTTLHours: copyValue(agentStored),
		HumanSessionTTLHours: copyValue(humanStored),
		AgentEffectiveHours:  effectiveHours(agentStored, AgentDefaultHours),
		HumanEffectiveHours:  effectiveHours(humanStored, HumanDefaultHours),
		AgentDefaultHours:    AgentDefaultHours,
		HumanDefaultHours:    HumanDefaultHours,
	}
}
