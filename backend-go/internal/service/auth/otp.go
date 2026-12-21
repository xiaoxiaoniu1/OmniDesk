package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"math/big"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
)

// SetMailSender 替换发信实现，不影响在途请求。
func (s *Service) SetMailSender(fn MailSenderFunc) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailSender = fn
}

func adminCodeKeys(email string) []string {
	return []string{"admin:login:code:" + email, "admin:login:fail:" + email, "admin:login:cooldown:" + email}
}

var issueCodeScript = redis.NewScript(`
if not redis.call('SET', KEYS[3], ARGV[4], 'EX', ARGV[3], 'NX') then return 0 end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
redis.call('DEL', KEYS[2])
return 1
`)

var rollbackCodeScript = redis.NewScript(`
local owner = redis.call('GET', KEYS[3])
if owner and owner ~= ARGV[2] then return 0 end
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1], KEYS[2], KEYS[3])
`)

// SendAdminCode 在同一冷却周期内只允许一次投递。
func (s *Service) SendAdminCode(ctx context.Context, rawEmail string) error {
	email, err := validateEmail(rawEmail)
	if err != nil {
		return err
	}
	if allowed, _ := s.adminPolicy(email); !allowed {
		return errcode.IllegalParam("该邮箱域名不允许登录后台")
	}
	code, err := randomSixDigitCode()
	if err != nil {
		return errcode.Internal("生成验证码失败")
	}
	keys, cfg := adminCodeKeys(email), s.cfg.Admin
	// 冷却键保存本次发送的标识，即使两轮恰好生成相同的六位数也能区分。
	owner := ids.NewID()
	issued, err := issueCodeScript.Run(ctx, s.rdb, keys, code, cfg.CodeTTLSeconds, cfg.CodeCooldownSeconds, owner).Int()
	if err != nil {
		return errcode.Internal("验证码服务暂不可用")
	}
	if issued == 0 {
		return errcode.IllegalParam("验证码发送过于频繁，请稍后再试")
	}

	s.mu.RLock()
	send := s.mailSender
	s.mu.RUnlock()
	body := fmt.Sprintf("您的登录验证码为 %s，%s内有效。如非本人操作，请忽略此邮件。", code, formatCodeTTL(cfg.CodeTTLSeconds))
	if err := send(ctx, email, "后台登录验证码", body); err != nil {
		// 即使请求已取消，也只回收本次发送的验证码，避免覆盖后续重发。
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if rollbackErr := rollbackCodeScript.Run(cleanup, s.rdb, keys, code, owner).Err(); rollbackErr != nil {
			logger.L().Warn("验证码发送回滚失败", zap.String("email", logger.MaskEmail(email)))
		}
		return err
	}
	logger.L().Info("登录验证码已写入", zap.String("email", logger.MaskEmail(email)), zap.Int("ttlSeconds", cfg.CodeTTLSeconds))
	return nil
}

// 先比对当前轮次，再原子核销或计入失败次数。过期的请求不能消耗新验证码的额度。
var consumeCodeScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if ARGV[2] == '1' then
    redis.call('DEL', KEYS[1], KEYS[2])
    return 1
end
local attempts = redis.call('INCR', KEYS[2])
if attempts >= tonumber(ARGV[3]) then
    redis.call('DEL', KEYS[1], KEYS[2])
elseif attempts == 1 then
    redis.call('PEXPIRE', KEYS[2], redis.call('PTTL', KEYS[1]))
end
return 0
`)

func (s *Service) consumeAdminCode(ctx context.Context, email, input string) bool {
	keys := adminCodeKeys(email)
	code, err := s.rdb.Get(ctx, keys[0]).Result()
	if err != nil || code == "" {
		return false
	}
	match := subtle.ConstantTimeCompare([]byte(code), []byte(input))
	used, err := consumeCodeScript.Run(ctx, s.rdb, keys[:2], code, match, s.cfg.Admin.CodeMaxAttempts).Int()
	return err == nil && used == 1
}

func randomSixDigitCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}
