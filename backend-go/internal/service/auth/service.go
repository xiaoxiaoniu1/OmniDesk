package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	StatusEnabled  int8 = 1
	StatusDisabled int8 = 0
	DefaultAccess       = "admin"

	refreshLockWait  = 3 * time.Second
	refreshLockLease = 5 * time.Second
	refreshDedupTTL  = 3 * time.Second

	defaultCustomerMaxAttempts = 5
	defaultCustomerLockSeconds = 300

	compareAndDeleteLua = "if redis.call('get', KEYS[1]) == ARGV[1] then return redis.call('del', KEYS[1]) else return 0 end"
)

var (
	customerUsernamePattern = regexp.MustCompile(`^[\p{L}\p{N}_-]{2,32}$`)
	simpleEmailPattern      = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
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

// Service 提供管理端 OTP 认证与客户端 PBKDF2 认证服务，并实现 port.AuthVerifier。
type Service struct {
	db                  *gorm.DB
	rdb                 *redis.Client
	cfg                 config.AuthConfig
	mailSender          MailSenderFunc
	customerMaxAttempts int
	customerLockSeconds int
	autoRegisterAdmin   bool
	allowedEmailDomains []string
}

// NewService 创建认证服务并填充默认令牌有效时长与安全防爆破策略。
func NewService(db *gorm.DB, rdb *redis.Client, cfg config.AuthConfig) *Service {
	normalizeAuthConfig(&cfg)
	return &Service{
		db:                  db,
		rdb:                 rdb,
		cfg:                 cfg,
		mailSender:          newDefaultMailSender(cfg.Admin),
		customerMaxAttempts: defaultCustomerMaxAttempts,
		customerLockSeconds: defaultCustomerLockSeconds,
		autoRegisterAdmin:   true,
	}
}

func normalizeAuthConfig(cfg *config.AuthConfig) {
	if cfg.Admin.CodeTTLSeconds <= 0 {
		cfg.Admin.CodeTTLSeconds = 300
	}
	if cfg.Admin.CodeCooldownSeconds <= 0 {
		cfg.Admin.CodeCooldownSeconds = 60
	}
	if cfg.Admin.CodeMaxAttempts <= 0 {
		cfg.Admin.CodeMaxAttempts = 5
	}
	if cfg.Admin.AccessTokenTTLSeconds <= 0 {
		cfg.Admin.AccessTokenTTLSeconds = 1800
	}
	if cfg.Admin.SessionTTLSeconds <= 0 {
		cfg.Admin.SessionTTLSeconds = 604800
	}
	if strings.TrimSpace(cfg.Admin.SessionCookieName) == "" {
		cfg.Admin.SessionCookieName = "admin_session"
	}
	if cfg.Customer.AccessTokenTTLSeconds <= 0 {
		cfg.Customer.AccessTokenTTLSeconds = 1800
	}
	if cfg.Customer.SessionTTLSeconds <= 0 {
		cfg.Customer.SessionTTLSeconds = 604800
	}
	if strings.TrimSpace(cfg.Customer.SessionCookieName) == "" {
		cfg.Customer.SessionCookieName = "customer_session"
	}
}

// SetMailSender 允许测试替换外发邮件实现。
func (s *Service) SetMailSender(fn MailSenderFunc) {
	if fn != nil {
		s.mailSender = fn
	}
}

// SetAdminDomainPolicy 可选配置后台登录域名白名单与自动注册开关。
func (s *Service) SetAdminDomainPolicy(autoRegister bool, allowedDomains []string) {
	s.autoRegisterAdmin = autoRegister
	s.allowedEmailDomains = allowedDomains
}

// Config 返回当前生效的认证配置副本。
func (s *Service) Config() config.AuthConfig {
	return s.cfg
}

// NormalizeEmail 统一去除首尾空白并转小写。
func NormalizeEmail(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func validateEmail(raw string) (string, error) {
	email := NormalizeEmail(raw)
	if email == "" {
		return "", errcode.IllegalParam("请输入邮箱")
	}
	if utf8.RuneCountInString(email) > 128 || len(email) > 128 {
		return "", errcode.IllegalParam("邮箱过长")
	}
	if !simpleEmailPattern.MatchString(email) {
		return "", errcode.IllegalParam("邮箱格式不正确")
	}
	return email, nil
}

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

// SendAdminCode 生成 6 位邮箱登录验证码、写入冷却锁与 Redis 并发送邮件。
func (s *Service) SendAdminCode(ctx context.Context, rawEmail string) error {
	// 1. 校验并规范化邮箱
	email, err := validateEmail(rawEmail)
	if err != nil {
		return err
	}
	// 2. 校验可选的域名白名单
	if !s.isEmailDomainAllowed(email) {
		logger.L().Info("拒绝非白名单域名发送验证码", zap.String("email", logger.MaskEmail(email)))
		return errcode.IllegalParam("该邮箱域名不允许登录后台")
	}
	// 3. 冷却期内直接拒绝，防止邮件轰炸
	cooldownKey := adminCooldownKey(email)
	ok, err := s.rdb.SetArgs(ctx, cooldownKey, "1", redis.SetArgs{
		Mode: "NX",
		TTL:  time.Duration(s.cfg.Admin.CodeCooldownSeconds) * time.Second,
	}).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return errcode.Internal("验证码服务暂不可用")
	}
	if ok != "OK" {
		logger.L().Info("验证码发送过快", zap.String("email", logger.MaskEmail(email)))
		return errcode.IllegalParam("验证码发送过于频繁，请稍后再试")
	}
	// 4. 写入验证码并清理上一轮错误计数
	code, err := randomSixDigitCode()
	if err != nil {
		_ = s.rdb.Del(ctx, cooldownKey).Err()
		return errcode.Internal("生成验证码失败")
	}
	codeKey := adminCodeKey(email)
	codeTTL := time.Duration(s.cfg.Admin.CodeTTLSeconds) * time.Second
	if err := s.rdb.Set(ctx, codeKey, code, codeTTL).Err(); err != nil {
		_ = s.rdb.Del(ctx, cooldownKey).Err()
		return errcode.Internal("保存验证码失败")
	}
	_ = s.rdb.Del(ctx, adminFailKey(email)).Err()

	// 5. 发送邮件；若失败则回滚验证码与冷却键以便用户立即重试
	body := fmt.Sprintf("您的登录验证码为 %s，%s内有效。如非本人操作，请忽略此邮件。",
		code, formatCodeTTL(s.cfg.Admin.CodeTTLSeconds))
	if err := s.mailSender(ctx, email, "后台登录验证码", body); err != nil {
		_ = s.rdb.Del(ctx, codeKey, cooldownKey).Err()
		return err
	}
	logger.L().Info("登录验证码已写入",
		zap.String("email", logger.MaskEmail(email)),
		zap.Int("ttlSeconds", s.cfg.Admin.CodeTTLSeconds),
	)
	return nil
}

// AdminLogin 校验后台邮箱验证码，按需自动注册，并签发单点互踢的长短令牌。
func (s *Service) AdminLogin(ctx context.Context, rawEmail, rawCaptcha, loginType string) (*AdminLoginResult, error) {
	// 1. 参数校验与一次性消费验证码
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

	// 2. 查询后台用户，不存在时自动注册
	user, err := s.findAdminByEmail(ctx, email)
	if err != nil {
		return nil, errcode.Internal("查询用户信息失败")
	}
	if user == nil {
		if !s.autoRegisterAdmin || !s.isEmailDomainAllowed(email) {
			logger.L().Info("后台未开放自动注册，拒绝未录入邮箱", zap.String("email", logger.MaskEmail(email)))
			return nil, errcode.IllegalParam("账号未开通，请联系管理员")
		}
		user, err = s.registerAdmin(ctx, email)
		if err != nil {
			return nil, errcode.Internal("自动创建后台账号失败")
		}
	}

	// 3. 拦截已禁用账号
	if user.Status != StatusEnabled {
		logger.L().Info("禁用账号尝试登录", zap.String("email", logger.MaskEmail(email)))
		return nil, errcode.IllegalParam("账号已禁用")
	}

	// 4. 签发长短令牌（同用户单会话互踢）
	res, err := s.issueAdminTokens(ctx, user, loginType)
	if err != nil {
		return nil, err
	}

	// 5. 非关键审计字段：更新最近登录时间
	now := time.Now()
	if err := s.db.WithContext(ctx).Model(&model.AdminUser{}).
		Where("id = ?", user.ID).
		Update("last_login_time", now).Error; err != nil {
		logger.L().Warn("更新后台最近登录时间失败", zap.String("userId", user.UserID))
	}
	logger.L().Info("后台登录成功",
		zap.String("userId", user.UserID),
		zap.String("email", logger.MaskEmail(email)),
	)
	return res, nil
}

// RefreshAdminAccessToken 使用长会话 Cookie 换取新短令牌（含短锁与 3 秒防并发互踢窗口）。
// 返回空字符串表示未登录或会话失效，由控制器统一响应 HTTP 401 + B0002。
func (s *Service) RefreshAdminAccessToken(ctx context.Context, sessionToken string) string {
	sessionToken = strings.TrimSpace(sessionToken)
	if sessionToken == "" {
		return ""
	}
	unlock, locked := s.tryLock(ctx, adminRefreshLockKey(sessionToken), refreshLockWait, refreshLockLease)
	if !locked {
		return ""
	}
	defer unlock()

	sessKey := adminSessionKey(sessionToken)
	raw, err := s.rdb.Get(ctx, sessKey).Result()
	if err != nil {
		return ""
	}
	userID, oldAccess, ok := splitPair(raw)
	if !ok {
		return ""
	}
	remain, err := s.rdb.PTTL(ctx, sessKey).Result()
	if err != nil || remain <= 0 {
		return ""
	}

	user, err := s.findAdminByUserID(ctx, userID)
	if err != nil || user == nil || user.Status != StatusEnabled {
		return ""
	}

	// 3 秒窗口内刚刷新过且新短令牌仍有效时直接复用，避免前端并发请求互踢
	recentKey := adminRefreshCacheKey(sessionToken)
	if recent, err := s.rdb.Get(ctx, recentKey).Result(); err == nil && recent != "" && recent == oldAccess {
		if ttl, err := s.rdb.PTTL(ctx, adminAccessKey(recent)).Result(); err == nil && ttl > 0 {
			return recent
		}
	}

	// 先写新短令牌 -> 再更新会话指针（不延长 7 天总寿命） -> 最后删旧短令牌
	newAccess := ids.NewToken(32)
	accessTTL := time.Duration(s.cfg.Admin.AccessTokenTTLSeconds) * time.Second
	if err := s.rdb.Set(ctx, adminAccessKey(newAccess), userID+"|"+sessionToken, accessTTL).Err(); err != nil {
		return ""
	}
	if err := s.rdb.Set(ctx, sessKey, userID+"|"+newAccess, remain).Err(); err != nil {
		_ = s.rdb.Del(ctx, adminAccessKey(newAccess)).Err()
		return ""
	}
	if newAccess != oldAccess {
		_ = s.rdb.Del(ctx, adminAccessKey(oldAccess)).Err()
	}
	_ = s.rdb.Set(ctx, recentKey, newAccess, refreshDedupTTL).Err()
	logger.L().Info("已刷新后台短令牌", zap.String("userId", userID))
	return newAccess
}

// AdminLogout 注销后台会话；当 Cookie 缺失时兜底用 Bearer 短令牌反查会话吊销。
func (s *Service) AdminLogout(ctx context.Context, sessionToken, bearerAccessToken string) {
	resolved := strings.TrimSpace(sessionToken)
	bearer := strings.TrimSpace(bearerAccessToken)
	if resolved == "" && bearer != "" {
		raw, err := s.rdb.Get(ctx, adminAccessKey(bearer)).Result()
		if err == nil {
			if _, sess, ok := splitPair(raw); ok {
				resolved = sess
			} else {
				_ = s.rdb.Del(ctx, adminAccessKey(bearer)).Err()
			}
		}
	}
	if resolved != "" {
		s.revokeAdminSession(ctx, resolved)
	}
	logger.L().Info("后台退出登录")
}

// VerifyAdminAccessToken 复核管理端短令牌有效性，实现 port.AuthVerifier。
func (s *Service) VerifyAdminAccessToken(ctx context.Context, accessToken string) (*port.AdminIdentity, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errcode.Unauthorized("未登录或访问令牌缺失")
	}
	accessRaw, err := s.rdb.Get(ctx, adminAccessKey(accessToken)).Result()
	if err != nil {
		return nil, errcode.Unauthorized("短令牌无效或已过期")
	}
	userID, sessToken, ok := splitPair(accessRaw)
	if !ok {
		return nil, errcode.Unauthorized("短令牌格式无效")
	}
	sessRaw, err := s.rdb.Get(ctx, adminSessionKey(sessToken)).Result()
	if err != nil {
		return nil, errcode.Unauthorized("会话已失效")
	}
	sessUserID, sessAccess, ok := splitPair(sessRaw)
	if !ok || sessUserID != userID || sessAccess != accessToken {
		return nil, errcode.Unauthorized("短令牌与会话不匹配")
	}
	user, err := s.findAdminByUserID(ctx, userID)
	if err != nil || user == nil || user.Status != StatusEnabled {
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

// AdminAccessTokenRemaining 返回有效后台短令牌的剩余有效期（供 IM 换票复核使用）。
func (s *Service) AdminAccessTokenRemaining(ctx context.Context, accessToken string) (time.Duration, bool) {
	if _, err := s.VerifyAdminAccessToken(ctx, accessToken); err != nil {
		return 0, false
	}
	remain, err := s.rdb.PTTL(ctx, adminAccessKey(strings.TrimSpace(accessToken))).Result()
	if err != nil || remain <= 0 {
		return 0, false
	}
	return remain, true
}

// RevokeAdminUserSession 主动吊销指定后台用户的当前在线会话。
func (s *Service) RevokeAdminUserSession(ctx context.Context, userID string) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return
	}
	oldSession, err := s.rdb.GetDel(ctx, adminUserSessionKey(userID)).Result()
	if err == nil && strings.TrimSpace(oldSession) != "" {
		s.revokeAdminSession(ctx, oldSession)
	}
}

// CustomerLogin 客户用户名密码登录（未注册自动注册，连续输错触发防爆破临时锁定）。
func (s *Service) CustomerLogin(ctx context.Context, rawUsername, rawPassword string) (*CustomerLoginResult, error) {
	// 1. 校验用户名与密码长度
	username, err := NormalizeUsername(rawUsername)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(rawPassword) == "" {
		return nil, errcode.IllegalParam("请输入密码")
	}
	pwRunes := utf8.RuneCountInString(rawPassword)
	if pwRunes < 6 || pwRunes > 64 {
		return nil, errcode.IllegalParam("密码长度为 6 到 64 位")
	}

	// 2. 进入高开销 PBKDF2 前先查防爆破锁定键
	exists, err := s.rdb.Exists(ctx, customerLoginLockKey(username)).Result()
	if err == nil && exists > 0 {
		logger.L().Info("客户登录处于错误锁定窗口", zap.String("username", logger.MaskUsername(username)))
		return nil, errcode.IllegalParam("密码错误次数过多，请稍后再试")
	}

	// 3. 查询或首次自动注册客户账号
	user, err := s.findCustomerByUsername(ctx, username)
	if err != nil {
		return nil, errcode.Internal("查询客户账号失败")
	}
	if user == nil {
		hashed, err := HashPassword(rawPassword)
		if err != nil {
			return nil, errcode.Internal("密码加密失败")
		}
		user, err = s.registerCustomer(ctx, username, hashed)
		if err != nil {
			return nil, errcode.Internal("注册客户账号失败")
		}
	}

	// 4. 校验 PBKDF2 密码摘要（含并发抢注回退行复核）；失败累计锁定计数
	if !VerifyPassword(rawPassword, user.PasswordHash) {
		s.recordCustomerLoginFailure(ctx, username)
		logger.L().Info("客户密码不匹配", zap.String("username", logger.MaskUsername(username)))
		return nil, errcode.IllegalParam("用户名或密码不正确")
	}
	_ = s.rdb.Del(ctx, customerLoginFailKey(username)).Err()

	// 5. 拦截禁用账号
	if user.Status != StatusEnabled {
		logger.L().Info("禁用客户尝试登录", zap.String("username", logger.MaskUsername(username)))
		return nil, errcode.IllegalParam("账号已禁用")
	}

	// 6. 签发长短令牌并更新最近登录时间
	res, err := s.issueCustomerTokens(ctx, user)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if err := s.db.WithContext(ctx).Model(&model.CustomerUser{}).
		Where("id = ?", user.ID).
		Update("last_login_time", now).Error; err != nil {
		logger.L().Warn("更新客户最近登录时间失败", zap.String("userId", user.UserID))
	}
	logger.L().Info("客户登录成功",
		zap.String("userId", user.UserID),
		zap.String("username", logger.MaskUsername(username)),
	)
	return res, nil
}

// RefreshCustomerAccessToken 使用客户长会话换取新短令牌（含短锁与 3 秒防互踢窗口）。
func (s *Service) RefreshCustomerAccessToken(ctx context.Context, sessionToken string) *CustomerRefreshResult {
	sessionToken = strings.TrimSpace(sessionToken)
	if sessionToken == "" {
		return nil
	}
	unlock, locked := s.tryLock(ctx, customerRefreshLockKey(sessionToken), refreshLockWait, refreshLockLease)
	if !locked {
		return nil
	}
	defer unlock()

	sessKey := customerSessionKey(sessionToken)
	raw, err := s.rdb.Get(ctx, sessKey).Result()
	if err != nil {
		return nil
	}
	userID, oldAccess, ok := splitPair(raw)
	if !ok {
		return nil
	}
	remain, err := s.rdb.PTTL(ctx, sessKey).Result()
	if err != nil || remain <= 0 {
		return nil
	}

	user, err := s.findCustomerByUserID(ctx, userID)
	if err != nil || user == nil || user.Status != StatusEnabled {
		return nil
	}

	accessTTL := time.Duration(s.cfg.Customer.AccessTokenTTLSeconds) * time.Second
	recentKey := customerRefreshCacheKey(sessionToken)
	if recent, err := s.rdb.Get(ctx, recentKey).Result(); err == nil && recent != "" && recent == oldAccess {
		if ttl, err := s.rdb.PTTL(ctx, customerAccessKey(recent)).Result(); err == nil && ttl > 0 {
			return &CustomerRefreshResult{
				AccessToken: recent,
				ExpiresAt:   time.Now().UnixMilli() + accessTTL.Milliseconds(),
			}
		}
	}

	newAccess := ids.NewToken(32)
	if err := s.rdb.Set(ctx, customerAccessKey(newAccess), userID+"|"+sessionToken, accessTTL).Err(); err != nil {
		return nil
	}
	if err := s.rdb.Set(ctx, sessKey, userID+"|"+newAccess, remain).Err(); err != nil {
		_ = s.rdb.Del(ctx, customerAccessKey(newAccess)).Err()
		return nil
	}
	if newAccess != oldAccess {
		_ = s.rdb.Del(ctx, customerAccessKey(oldAccess)).Err()
	}
	_ = s.rdb.Set(ctx, recentKey, newAccess, refreshDedupTTL).Err()
	logger.L().Info("已刷新客户短令牌", zap.String("userId", userID))
	return &CustomerRefreshResult{
		AccessToken: newAccess,
		ExpiresAt:   time.Now().UnixMilli() + accessTTL.Milliseconds(),
	}
}

// CustomerLogout 注销客户长会话与关联短令牌。
func (s *Service) CustomerLogout(ctx context.Context, sessionToken, bearerAccessToken string) {
	resolved := strings.TrimSpace(sessionToken)
	bearer := strings.TrimSpace(bearerAccessToken)
	if resolved == "" && bearer != "" {
		raw, err := s.rdb.Get(ctx, customerAccessKey(bearer)).Result()
		if err == nil {
			if _, sess, ok := splitPair(raw); ok {
				resolved = sess
			} else {
				_ = s.rdb.Del(ctx, customerAccessKey(bearer)).Err()
			}
		}
	}
	if resolved != "" {
		s.revokeCustomerSession(ctx, resolved)
	}
	logger.L().Info("客户退出登录")
}

// VerifyCustomerAccessToken 复核客户短令牌有效性，实现 port.AuthVerifier。
func (s *Service) VerifyCustomerAccessToken(ctx context.Context, accessToken string) (*port.CustomerIdentity, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, errcode.Unauthorized("未登录或访问令牌缺失")
	}
	accessKey := customerAccessKey(accessToken)
	accessRaw, err := s.rdb.Get(ctx, accessKey).Result()
	if err != nil {
		return nil, errcode.Unauthorized("短令牌无效或已过期")
	}
	userID, sessToken, ok := splitPair(accessRaw)
	if !ok {
		return nil, errcode.Unauthorized("短令牌格式无效")
	}
	sessRaw, err := s.rdb.Get(ctx, customerSessionKey(sessToken)).Result()
	if err != nil {
		return nil, errcode.Unauthorized("会话已失效")
	}
	sessUserID, sessAccess, ok := splitPair(sessRaw)
	if !ok || sessUserID != userID || sessAccess != accessToken {
		return nil, errcode.Unauthorized("短令牌与会话不匹配")
	}
	user, err := s.findCustomerByUserID(ctx, userID)
	if err != nil || user == nil || user.Status != StatusEnabled {
		return nil, errcode.Unauthorized("客户账号不可用")
	}
	if remain, err := s.rdb.PTTL(ctx, accessKey).Result(); err != nil || remain <= 0 {
		return nil, errcode.Unauthorized("短令牌已过期")
	}
	return &port.CustomerIdentity{
		UserID:   user.UserID,
		Username: user.Username,
		Nickname: user.Nickname,
	}, nil
}

// CustomerAccessTokenRemaining 返回有效客户短令牌的剩余有效期。
func (s *Service) CustomerAccessTokenRemaining(ctx context.Context, accessToken string) (time.Duration, bool) {
	if _, err := s.VerifyCustomerAccessToken(ctx, accessToken); err != nil {
		return 0, false
	}
	remain, err := s.rdb.PTTL(ctx, customerAccessKey(strings.TrimSpace(accessToken))).Result()
	if err != nil || remain <= 0 {
		return 0, false
	}
	return remain, true
}

// RevokeCustomerUserSession 吊销指定客户的当前在线会话。
func (s *Service) RevokeCustomerUserSession(ctx context.Context, userID string) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return
	}
	oldSession, err := s.rdb.GetDel(ctx, customerUserSessionKey(userID)).Result()
	if err == nil && strings.TrimSpace(oldSession) != "" {
		s.revokeCustomerSession(ctx, oldSession)
	}
}

func (s *Service) consumeAdminCode(ctx context.Context, email, input string) bool {
	codeKey := adminCodeKey(email)
	cached, err := s.rdb.Get(ctx, codeKey).Result()
	if err != nil || cached == "" {
		logger.L().Info("验证码不存在或已过期", zap.String("email", logger.MaskEmail(email)))
		return false
	}
	failKey := adminFailKey(email)
	if subtle.ConstantTimeCompare([]byte(cached), []byte(input)) != 1 {
		attempt, err := s.rdb.Incr(ctx, failKey).Result()
		if err == nil {
			if attempt == 1 {
				_ = s.rdb.Expire(ctx, failKey, time.Duration(s.cfg.Admin.CodeTTLSeconds)*time.Second).Err()
			}
			if attempt >= int64(s.cfg.Admin.CodeMaxAttempts) {
				_ = s.rdb.Del(ctx, codeKey, failKey).Err()
				logger.L().Info("验证码错误次数过多，已作废", zap.String("email", logger.MaskEmail(email)))
			}
		}
		return false
	}
	// 使用 Lua Compare-And-Delete 原子取走验证码，确保并发重放只有一次成功
	deleted, err := s.rdb.Eval(ctx, compareAndDeleteLua, []string{codeKey}, cached).Int64()
	_ = s.rdb.Del(ctx, failKey).Err()
	return err == nil && deleted == 1
}

func (s *Service) issueAdminTokens(ctx context.Context, user *model.AdminUser, loginType string) (*AdminLoginResult, error) {
	unlock, locked := s.tryLock(ctx, adminUserIssueLockKey(user.UserID), refreshLockWait, refreshLockLease)
	if !locked {
		return nil, errcode.IllegalParam("当前账号正在登录，请稍后重试")
	}
	defer unlock()

	// 1. 作废上一张会话
	s.RevokeAdminUserSession(ctx, user.UserID)

	// 2. 生成新长短令牌并按纯字符串写入 Redis
	sessionToken := ids.NewToken(32)
	accessToken := ids.NewToken(32)
	sessionTTL := time.Duration(s.cfg.Admin.SessionTTLSeconds) * time.Second
	accessTTL := time.Duration(s.cfg.Admin.AccessTokenTTLSeconds) * time.Second

	if err := s.rdb.Set(ctx, adminSessionKey(sessionToken), user.UserID+"|"+accessToken, sessionTTL).Err(); err != nil {
		return nil, errcode.Internal("写入会话失败")
	}
	if err := s.rdb.Set(ctx, adminAccessKey(accessToken), user.UserID+"|"+sessionToken, accessTTL).Err(); err != nil {
		_ = s.rdb.Del(ctx, adminSessionKey(sessionToken)).Err()
		return nil, errcode.Internal("写入访问令牌失败")
	}
	if err := s.rdb.Set(ctx, adminUserSessionKey(user.UserID), sessionToken, sessionTTL).Err(); err != nil {
		_ = s.rdb.Del(ctx, adminSessionKey(sessionToken), adminAccessKey(accessToken)).Err()
		return nil, errcode.Internal("写入用户会话索引失败")
	}

	resolvedType := strings.TrimSpace(loginType)
	if resolvedType == "" {
		resolvedType = "email"
	}
	return &AdminLoginResult{
		UserID:       user.UserID,
		Access:       user.Access,
		Type:         resolvedType,
		AccessToken:  accessToken,
		SessionToken: sessionToken,
		SessionTTL:   sessionTTL,
	}, nil
}

func (s *Service) revokeAdminSession(ctx context.Context, sessionToken string) {
	unlock, locked := s.tryLock(ctx, adminRefreshLockKey(sessionToken), refreshLockWait, refreshLockLease)
	if locked {
		defer unlock()
	}
	_ = s.rdb.Del(ctx, adminRefreshCacheKey(sessionToken)).Err()
	raw, err := s.rdb.GetDel(ctx, adminSessionKey(sessionToken)).Result()
	if err != nil {
		return
	}
	userID, accessToken, ok := splitPair(raw)
	if !ok {
		return
	}
	_ = s.rdb.Del(ctx, adminAccessKey(accessToken)).Err()
	_ = s.rdb.Eval(ctx, compareAndDeleteLua, []string{adminUserSessionKey(userID)}, sessionToken).Err()
	logger.L().Info("后台会话已注销", zap.String("userId", userID))
}

func (s *Service) issueCustomerTokens(ctx context.Context, user *model.CustomerUser) (*CustomerLoginResult, error) {
	unlock, locked := s.tryLock(ctx, customerUserIssueLockKey(user.UserID), refreshLockWait, refreshLockLease)
	if !locked {
		return nil, errcode.IllegalParam("当前账号正在登录，请稍后重试")
	}
	defer unlock()

	s.RevokeCustomerUserSession(ctx, user.UserID)

	sessionToken := ids.NewToken(32)
	accessToken := ids.NewToken(32)
	sessionTTL := time.Duration(s.cfg.Customer.SessionTTLSeconds) * time.Second
	accessTTL := time.Duration(s.cfg.Customer.AccessTokenTTLSeconds) * time.Second

	if err := s.rdb.Set(ctx, customerSessionKey(sessionToken), user.UserID+"|"+accessToken, sessionTTL).Err(); err != nil {
		return nil, errcode.Internal("写入客户会话失败")
	}
	if err := s.rdb.Set(ctx, customerAccessKey(accessToken), user.UserID+"|"+sessionToken, accessTTL).Err(); err != nil {
		_ = s.rdb.Del(ctx, customerSessionKey(sessionToken)).Err()
		return nil, errcode.Internal("写入客户访问令牌失败")
	}
	if err := s.rdb.Set(ctx, customerUserSessionKey(user.UserID), sessionToken, sessionTTL).Err(); err != nil {
		_ = s.rdb.Del(ctx, customerSessionKey(sessionToken), customerAccessKey(accessToken)).Err()
		return nil, errcode.Internal("写入客户会话索引失败")
	}

	return &CustomerLoginResult{
		UserID:       user.UserID,
		Username:     user.Username,
		Nickname:     user.Nickname,
		AccessToken:  accessToken,
		SessionToken: sessionToken,
		SessionTTL:   sessionTTL,
		ExpiresAt:    time.Now().UnixMilli() + accessTTL.Milliseconds(),
	}, nil
}

func (s *Service) revokeCustomerSession(ctx context.Context, sessionToken string) {
	unlock, locked := s.tryLock(ctx, customerRefreshLockKey(sessionToken), refreshLockWait, refreshLockLease)
	if locked {
		defer unlock()
	}
	_ = s.rdb.Del(ctx, customerRefreshCacheKey(sessionToken)).Err()
	raw, err := s.rdb.GetDel(ctx, customerSessionKey(sessionToken)).Result()
	if err != nil {
		return
	}
	userID, accessToken, ok := splitPair(raw)
	if !ok {
		return
	}
	_ = s.rdb.Del(ctx, customerAccessKey(accessToken)).Err()
	_ = s.rdb.Eval(ctx, compareAndDeleteLua, []string{customerUserSessionKey(userID)}, sessionToken).Err()
	logger.L().Info("客户会话已注销", zap.String("userId", userID))
}

func (s *Service) recordCustomerLoginFailure(ctx context.Context, username string) {
	failKey := customerLoginFailKey(username)
	attempt, err := s.rdb.Incr(ctx, failKey).Result()
	if err != nil {
		return
	}
	lockDuration := time.Duration(s.customerLockSeconds) * time.Second
	if attempt == 1 {
		_ = s.rdb.Expire(ctx, failKey, lockDuration).Err()
	}
	if attempt >= int64(s.customerMaxAttempts) {
		_ = s.rdb.Set(ctx, customerLoginLockKey(username), "1", lockDuration).Err()
		_ = s.rdb.Del(ctx, failKey).Err()
		logger.L().Info("客户密码连续输错达到上限，已临时锁定",
			zap.String("username", logger.MaskUsername(username)),
			zap.Int("lockSeconds", s.customerLockSeconds),
		)
	}
}

func (s *Service) findAdminByEmail(ctx context.Context, email string) (*model.AdminUser, error) {
	var user model.AdminUser
	err := s.db.WithContext(ctx).Where("email = ?", email).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func (s *Service) findAdminByUserID(ctx context.Context, userID string) (*model.AdminUser, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, nil
	}
	var user model.AdminUser
	err := s.db.WithContext(ctx).Where("user_id = ?", userID).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func (s *Service) registerAdmin(ctx context.Context, email string) (*model.AdminUser, error) {
	user := &model.AdminUser{
		UserID:   ids.NewID(),
		Email:    email,
		Nickname: adminNicknameOf(email),
		Avatar:   "",
		Access:   DefaultAccess,
		Status:   StatusEnabled,
	}
	if err := s.db.WithContext(ctx).Create(user).Error; err != nil {
		existing, findErr := s.findAdminByEmail(ctx, email)
		if findErr == nil && existing != nil {
			return existing, nil
		}
		return nil, err
	}
	return user, nil
}

func (s *Service) findCustomerByUsername(ctx context.Context, username string) (*model.CustomerUser, error) {
	var user model.CustomerUser
	err := s.db.WithContext(ctx).Where("username = ?", username).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func (s *Service) findCustomerByUserID(ctx context.Context, userID string) (*model.CustomerUser, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, nil
	}
	var user model.CustomerUser
	err := s.db.WithContext(ctx).Where("user_id = ?", userID).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func (s *Service) registerCustomer(ctx context.Context, username, passwordHash string) (*model.CustomerUser, error) {
	user := &model.CustomerUser{
		UserID:       ids.NewID(),
		Username:     username,
		PasswordHash: passwordHash,
		Nickname:     username,
		Status:       StatusEnabled,
	}
	if err := s.db.WithContext(ctx).Create(user).Error; err != nil {
		existing, findErr := s.findCustomerByUsername(ctx, username)
		if findErr == nil && existing != nil {
			return existing, nil
		}
		return nil, err
	}
	return user, nil
}

func (s *Service) isEmailDomainAllowed(normalizedEmail string) bool {
	if len(s.allowedEmailDomains) == 0 {
		return true
	}
	at := strings.LastIndexByte(normalizedEmail, '@')
	if at < 0 || at == len(normalizedEmail)-1 {
		return false
	}
	domain := normalizedEmail[at+1:]
	for _, item := range s.allowedEmailDomains {
		if d := strings.ToLower(strings.TrimSpace(item)); d != "" && d == domain {
			return true
		}
	}
	return false
}

// tryLock 基于 Redis SET NX PX + Lua Compare-And-Delete 实现轻量分布式短锁。
func (s *Service) tryLock(ctx context.Context, key string, wait, lease time.Duration) (func(), bool) {
	owner := ids.NewToken(16)
	deadline := time.Now().Add(wait)
	for {
		ok, err := s.rdb.SetArgs(ctx, key, owner, redis.SetArgs{
			Mode: "NX",
			TTL:  lease,
		}).Result()
		if err == nil && ok == "OK" {
			return func() {
				_ = s.rdb.Eval(context.Background(), compareAndDeleteLua, []string{key}, owner).Err()
			}, true
		}
		if time.Now().After(deadline) {
			return func() {}, false
		}
		select {
		case <-ctx.Done():
			return func() {}, false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func adminNicknameOf(email string) string {
	local := email
	if at := strings.IndexByte(email, '@'); at > 0 {
		local = email[:at]
	}
	local = strings.TrimSpace(local)
	if local == "" {
		return "user"
	}
	runes := []rune(local)
	if len(runes) > 64 {
		return string(runes[:64])
	}
	return local
}

func randomSixDigitCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func splitPair(raw string) (string, string, bool) {
	if raw == "" {
		return "", "", false
	}
	first := strings.IndexByte(raw, '|')
	last := strings.LastIndexByte(raw, '|')
	if first <= 0 || first != last || first == len(raw)-1 {
		return "", "", false
	}
	return raw[:first], raw[first+1:], true
}

func adminCodeKey(email string) string             { return "admin:login:code:" + email }
func adminCooldownKey(email string) string         { return "admin:login:cooldown:" + email }
func adminFailKey(email string) string             { return "admin:login:fail:" + email }
func adminSessionKey(token string) string          { return "admin:session:" + token }
func adminAccessKey(token string) string           { return "admin:access:" + token }
func adminUserSessionKey(userID string) string     { return "admin:user-session:" + userID }
func adminRefreshLockKey(token string) string      { return "admin:session:refresh-lock:" + token }
func adminRefreshCacheKey(token string) string     { return "admin:session:refresh-recent:" + token }
func adminUserIssueLockKey(userID string) string   { return "admin:user-session:lock:" + userID }

func customerSessionKey(token string) string        { return "api:customer:session:" + token }
func customerAccessKey(token string) string         { return "api:customer:access:" + token }
func customerUserSessionKey(userID string) string   { return "api:customer:user-session:" + userID }
func customerRefreshLockKey(token string) string    { return "api:customer:session:refresh-lock:" + token }
func customerRefreshCacheKey(token string) string   { return "api:customer:session:refresh-recent:" + token }
func customerUserIssueLockKey(userID string) string { return "api:customer:user-session:lock:" + userID }
func customerLoginFailKey(username string) string   { return "api:customer:login:fail:" + username }
func customerLoginLockKey(username string) string   { return "api:customer:login:lock:" + username }
