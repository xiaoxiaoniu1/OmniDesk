package auth

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
)

var simpleEmailPattern = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

// NormalizeEmail 统一去除首尾空白并转小写。
func NormalizeEmail(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func validateEmail(raw string) (string, error) {
	email := NormalizeEmail(raw)
	if email == "" {
		return "", errcode.IllegalParam("请输入邮箱")
	}
	if len(email) > 128 {
		return "", errcode.IllegalParam("邮箱过长")
	}
	if !simpleEmailPattern.MatchString(email) {
		return "", errcode.IllegalParam("邮箱格式不正确")
	}
	return email, nil
}

// SetAdminDomainPolicy 安装独立的域名白名单副本，空列表表示不限域名。
func (s *Service) SetAdminDomainPolicy(autoRegister bool, allowedDomains []string) {
	domains := make([]string, len(allowedDomains))
	for i, domain := range allowedDomains {
		domains[i] = NormalizeEmail(domain)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoRegisterAdmin = autoRegister
	s.allowedEmailDomains = domains
}

func (s *Service) adminPolicy(email string) (allowed, autoRegister bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, domain, _ := strings.Cut(email, "@")
	allowed = len(s.allowedEmailDomains) == 0 || slices.Contains(s.allowedEmailDomains, domain)
	return allowed, s.autoRegisterAdmin
}

// AdminLogin 先核销验证码，再读取或按策略注册后台账号。
func (s *Service) AdminLogin(ctx context.Context, rawEmail, rawCaptcha, loginType string) (*AdminLoginResult, error) {
	email, err := validateEmail(rawEmail)
	if err != nil {
		return nil, err
	}
	captcha := strings.TrimSpace(rawCaptcha)
	if captcha == "" {
		return nil, errcode.IllegalParam("请输入验证码")
	}
	if utf8.RuneCountInString(captcha) > 16 {
		return nil, errcode.IllegalParam("验证码格式不正确")
	}
	if !s.consumeAdminCode(ctx, email, captcha) {
		return nil, errcode.IllegalParam("验证码错误或已过期")
	}

	user, err := s.adminAccount(ctx, email)
	if err != nil {
		return nil, err
	}
	if user.Status != StatusEnabled {
		return nil, errcode.IllegalParam("账号已禁用")
	}
	pair, err := s.admin.issue(ctx, user.UserID)
	if err != nil {
		return nil, err
	}
	s.recordLogin(ctx, user, user.UserID)
	logger.L().Info("后台登录成功", zap.String("userId", user.UserID), zap.String("email", logger.MaskEmail(email)))
	return &AdminLoginResult{
		UserID:       user.UserID,
		Access:       user.Access,
		Type:         cmp.Or(strings.TrimSpace(loginType), "email"),
		AccessToken:  pair.access,
		SessionToken: pair.session,
		SessionTTL:   s.admin.sessionTTL,
	}, nil
}

func (s *Service) adminAccount(ctx context.Context, email string) (*model.AdminUser, error) {
	lookup := model.AdminUser{Email: email}
	user, _, err := findOrRegister(s.db.WithContext(ctx), lookup, func() (*model.AdminUser, error) {
		if allowed, register := s.adminPolicy(email); !allowed || !register {
			return nil, errcode.IllegalParam("账号未开通，请联系管理员")
		}
		local, _, _ := strings.Cut(email, "@")
		name := []rune(local)
		return &model.AdminUser{
			UserID:   ids.NewID(),
			Email:    email,
			Nickname: string(name[:min(len(name), 64)]),
			Access:   DefaultAccess,
			Status:   StatusEnabled,
		}, nil
	}, "自动创建后台账号失败")
	return user, err
}

func (s *Service) RefreshAdminAccessToken(ctx context.Context, sessionToken string) string {
	pair, _ := s.admin.refresh(ctx, sessionToken, s.adminEnabled)
	return pair.access
}

func (s *Service) adminEnabled(ctx context.Context, uid string) bool {
	return s.enabledUser(ctx, uid).Select("id").Take(&model.AdminUser{}).Error == nil
}

func (s *Service) AdminLogout(ctx context.Context, sessionToken, bearerAccessToken string) {
	s.admin.logout(ctx, sessionToken, bearerAccessToken)
}

func (s *Service) RevokeAdminUserSession(ctx context.Context, userID string) {
	s.admin.revokeUser(ctx, userID)
}

func (s *Service) VerifyAdminAccessToken(ctx context.Context, accessToken string) (*port.AdminIdentity, error) {
	uid, _, err := s.admin.verify(ctx, accessToken)
	if err != nil {
		return nil, err
	}
	var user model.AdminUser
	if err := s.enabledUser(ctx, uid).Take(&user).Error; err != nil {
		return nil, errcode.Unauthorized("用户不可用或已禁用")
	}
	return &port.AdminIdentity{
		UserID:   user.UserID,
		Email:    user.Email,
		Nickname: user.Nickname,
		Avatar:   user.Avatar,
		Access:   user.Access,
	}, nil
}

func (s *Service) AdminAccessTokenRemaining(ctx context.Context, accessToken string) (time.Duration, bool) {
	uid, ttl, err := s.admin.verify(ctx, accessToken)
	if err != nil || !s.adminEnabled(ctx, uid) {
		return 0, false
	}
	return ttl, true
}
