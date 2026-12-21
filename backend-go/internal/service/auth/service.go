package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	StatusEnabled  int8 = 1
	StatusDisabled int8 = 0
	DefaultAccess       = "admin"
)

// 编译期断言实现 port.AuthVerifier。
var _ port.AuthVerifier = (*Service)(nil)

// AdminLoginResult 封装管理端验证码登录签发的长短令牌。
type AdminLoginResult struct {
	UserID       string
	Access       string
	Type         string
	AccessToken  string
	SessionToken string
	SessionTTL   time.Duration
}

// CustomerLoginResult 封装客户端用户名密码登录签发的长短令牌与过期毫秒时间戳。
type CustomerLoginResult struct {
	UserID       string
	Username     string
	Nickname     string
	AccessToken  string
	SessionToken string
	SessionTTL   time.Duration
	ExpiresAt    int64
}

// CustomerRefreshResult 封装客户端刷新短令牌结果。
type CustomerRefreshResult struct {
	AccessToken string
	ExpiresAt   int64
}

// Service 共享登录与会话逻辑，两个身份域使用独立的账号表和 Redis 前缀。
type Service struct {
	db              *gorm.DB
	rdb             *redis.Client
	cfg             config.AuthConfig
	admin, customer sessionStore

	mu                  sync.RWMutex
	mailSender          MailSenderFunc
	autoRegisterAdmin   bool
	allowedEmailDomains []string
}

// NewService 为两个登录域分别固定 Redis 前缀和过期策略。
func NewService(db *gorm.DB, rdb *redis.Client, cfg config.AuthConfig) *Service {
	normalizeAuthConfig(&cfg)
	admin, customer := cfg.Admin, cfg.Customer
	return &Service{
		db:                db,
		rdb:               rdb,
		cfg:               cfg,
		admin:             newSessionStore(rdb, "admin:", admin.SessionTTLSeconds, admin.AccessTokenTTLSeconds),
		customer:          newSessionStore(rdb, "api:customer:", customer.SessionTTLSeconds, customer.AccessTokenTTLSeconds),
		mailSender:        newDefaultMailSender(cfg.Admin),
		autoRegisterAdmin: true,
	}
}

// Config 返回构造时生效的配置副本。
func (s *Service) Config() config.AuthConfig { return s.cfg }

func normalizeAuthConfig(cfg *config.AuthConfig) {
	admin, customer := &cfg.Admin, &cfg.Customer
	defaultInt := func(n *int, fallback int) {
		if *n <= 0 {
			*n = fallback
		}
	}
	defaultInt(&admin.CodeTTLSeconds, 300)
	defaultInt(&admin.CodeCooldownSeconds, 60)
	defaultInt(&admin.CodeMaxAttempts, 5)
	defaultInt(&admin.AccessTokenTTLSeconds, 1800)
	defaultInt(&customer.AccessTokenTTLSeconds, 1800)
	defaultInt(&admin.SessionTTLSeconds, 604800)
	defaultInt(&customer.SessionTTLSeconds, 604800)
	if strings.TrimSpace(admin.SessionCookieName) == "" {
		admin.SessionCookieName = "admin_session"
	}
	if strings.TrimSpace(customer.SessionCookieName) == "" {
		customer.SessionCookieName = "customer_session"
	}
}

// 注册遇到并发写入时，使用库中实际生效的账号继续校验。
// 只有本次确实写入新账号才返回 created=true。
func findOrRegister[T model.AdminUser | model.CustomerUser](
	db *gorm.DB, lookup T, register func() (*T, error), failure string,
) (user *T, created bool, err error) {
	find := func() (*T, error) {
		var row T
		err := db.Where(&lookup).Take(&row).Error
		return &row, err
	}
	user, err = find()
	if err == nil {
		return user, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, errcode.Internal("查询用户信息失败")
	}
	user, err = register()
	if err != nil {
		return nil, false, err
	}
	if err := db.Create(user).Error; err == nil {
		return user, true, nil
	}
	user, err = find()
	if err != nil {
		return nil, false, errcode.Internal(failure)
	}
	return user, false, nil
}

func (s *Service) enabledUser(ctx context.Context, uid string) *gorm.DB {
	return s.db.WithContext(ctx).Where("user_id = ? AND status = ?", uid, StatusEnabled)
}

func (s *Service) recordLogin(ctx context.Context, user any, userID string) {
	if err := s.db.WithContext(ctx).Model(user).Update("last_login_time", time.Now()).Error; err != nil {
		logger.L().Warn("更新最近登录时间失败", zap.String("userId", userID))
	}
}
