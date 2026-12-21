package auth

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
)

const (
	customerMaxAttempts = 5
	customerLockSeconds = 300
)

var customerUsernamePattern = regexp.MustCompile(`^[\p{L}\p{N}_-]{2,32}$`)

// NormalizeUsername 校验并规范化客户用户名（去空白 + 转小写 + 2~32 位字母/数字/中文/下划线/横线）。
func NormalizeUsername(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errcode.IllegalParam("请输入用户名")
	}
	if utf8.RuneCountInString(trimmed) > 32 {
		return "", errcode.IllegalParam("用户名过长")
	}
	name := strings.ToLower(trimmed)
	if !customerUsernamePattern.MatchString(name) {
		return "", errcode.IllegalParam("用户名需为 2 到 32 位字母、数字、中文、下划线或横线")
	}
	return name, nil
}

func (s *Service) CustomerLogin(ctx context.Context, rawUsername, rawPassword string) (*CustomerLoginResult, error) {
	username, err := NormalizeUsername(rawUsername)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(rawPassword) == "" {
		return nil, errcode.IllegalParam("请输入密码")
	}
	if n := utf8.RuneCountInString(rawPassword); n < 6 || n > 64 {
		return nil, errcode.IllegalParam("密码长度为 6 到 64 位")
	}

	user, err := s.authenticateCustomer(ctx, username, rawPassword)
	if err != nil {
		return nil, err
	}
	pair, err := s.customer.issue(ctx, user.UserID)
	if err != nil {
		return nil, err
	}
	s.recordLogin(ctx, user, user.UserID)
	logger.L().Info("客户登录成功", zap.String("userId", user.UserID), zap.String("username", logger.MaskUsername(username)))
	return &CustomerLoginResult{
		UserID:       user.UserID,
		Username:     user.Username,
		Nickname:     user.Nickname,
		AccessToken:  pair.access,
		SessionToken: pair.session,
		SessionTTL:   s.customer.sessionTTL,
		ExpiresAt:    pair.expiresAt,
	}, nil
}

func (s *Service) authenticateCustomer(ctx context.Context, username, password string) (*model.CustomerUser, error) {
	lockKey := "api:customer:login:lock:" + username
	failKey := "api:customer:login:fail:" + username
	// 高开销的密码派生之前先检查锁定状态。
	locked, err := s.rdb.Exists(ctx, lockKey).Result()
	if err != nil {
		return nil, errcode.Internal("登录服务暂不可用")
	}
	if locked != 0 {
		return nil, errcode.IllegalParam("密码错误次数过多，请稍后再试")
	}

	lookup := model.CustomerUser{Username: username}
	user, created, err := findOrRegister(s.db.WithContext(ctx), lookup, func() (*model.CustomerUser, error) {
		hash, err := HashPassword(password)
		if err != nil {
			return nil, errcode.Internal("密码加密失败")
		}
		return &model.CustomerUser{
			UserID:       ids.NewID(),
			Username:     username,
			Nickname:     username,
			PasswordHash: hash,
			Status:       StatusEnabled,
		}, nil
	}, "注册客户账号失败")
	if err != nil {
		return nil, err
	}

	// 重新检查锁定状态，防止并发请求在密码校验期间达到失败上限。
	valid := created || VerifyPassword(password, user.PasswordHash)
	keys := []string{lockKey, failKey}
	decision, err := customerAttemptScript.Run(ctx, s.rdb, keys, valid, customerMaxAttempts, customerLockSeconds).Int()
	if err != nil {
		return nil, errcode.Internal("登录服务暂不可用")
	}
	if decision == -1 {
		return nil, errcode.IllegalParam("密码错误次数过多，请稍后再试")
	}
	if decision != 1 || !valid {
		return nil, errcode.IllegalParam("用户名或密码不正确")
	}
	if user.Status != StatusEnabled {
		return nil, errcode.IllegalParam("账号已禁用")
	}
	return user, nil
}

var customerAttemptScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then return -1 end
if ARGV[1] == '1' then
    redis.call('DEL', KEYS[2])
    return 1
end
local attempts = redis.call('INCR', KEYS[2])
if attempts == 1 then redis.call('EXPIRE', KEYS[2], ARGV[3]) end
if attempts >= tonumber(ARGV[2]) then
    redis.call('SET', KEYS[1], '1', 'EX', ARGV[3])
    redis.call('DEL', KEYS[2])
end
return 0
`)

func (s *Service) RefreshCustomerAccessToken(ctx context.Context, sessionToken string) *CustomerRefreshResult {
	pair, ok := s.customer.refresh(ctx, sessionToken, s.customerEnabled)
	if !ok {
		return nil
	}
	return &CustomerRefreshResult{AccessToken: pair.access, ExpiresAt: pair.expiresAt}
}

func (s *Service) customerEnabled(ctx context.Context, uid string) bool {
	return s.enabledUser(ctx, uid).Select("id").Take(&model.CustomerUser{}).Error == nil
}

func (s *Service) CustomerLogout(ctx context.Context, sessionToken, bearerAccessToken string) {
	s.customer.logout(ctx, sessionToken, bearerAccessToken)
}

func (s *Service) RevokeCustomerUserSession(ctx context.Context, userID string) {
	s.customer.revokeUser(ctx, userID)
}

func (s *Service) VerifyCustomerAccessToken(ctx context.Context, accessToken string) (*port.CustomerIdentity, error) {
	uid, _, err := s.customer.verify(ctx, accessToken)
	if err != nil {
		return nil, err
	}
	var user model.CustomerUser
	err = s.enabledUser(ctx, uid).Select("user_id", "username", "nickname").Take(&user).Error
	if err != nil {
		return nil, errcode.Unauthorized("客户账号不可用")
	}
	return &port.CustomerIdentity{UserID: user.UserID, Username: user.Username, Nickname: user.Nickname}, nil
}

func (s *Service) CustomerAccessTokenRemaining(ctx context.Context, accessToken string) (time.Duration, bool) {
	uid, ttl, err := s.customer.verify(ctx, accessToken)
	if err != nil || !s.customerEnabled(ctx, uid) {
		return 0, false
	}
	return ttl, true
}
