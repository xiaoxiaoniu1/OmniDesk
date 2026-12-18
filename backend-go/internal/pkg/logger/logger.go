package logger

import (
	"strings"
	"sync"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var (
	global *zap.Logger
	once   sync.Once
)

// L 返回全局结构化日志实例。严禁在日志中输出明文验证码、Token、密钥或客户隐私内容。
func L() *zap.Logger {
	once.Do(func() {
		cfg := zap.NewProductionConfig()
		cfg.EncoderConfig.TimeKey = "ts"
		cfg.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
		l, err := cfg.Build()
		if err != nil {
			l = zap.NewNop()
		}
		global = l
	})
	return global
}

// MaskEmail 脱敏邮箱用于安全日志审计，例如 "ab***@example.com"。
func MaskEmail(email string) string {
	email = strings.TrimSpace(email)
	at := strings.IndexByte(email, '@')
	if at <= 0 {
		return "***"
	}
	local := email[:at]
	domain := email[at:]
	if len(local) <= 2 {
		return local[:1] + "***" + domain
	}
	return local[:2] + "***" + domain
}

// MaskUsername 脱敏客户用户名。
func MaskUsername(u string) string {
	r := []rune(strings.TrimSpace(u))
	if len(r) == 0 {
		return "***"
	}
	if len(r) <= 2 {
		return string(r[:1]) + "***"
	}
	return string(r[:2]) + "***"
}
