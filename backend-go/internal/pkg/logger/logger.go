package logger

import (
	"strings"
	"sync"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var production = sync.OnceValue(func() *zap.Logger {
	cfg := zap.NewProductionConfig()
	cfg.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	log, err := cfg.Build()
	if err != nil {
		return zap.NewNop()
	}
	return log
})

// L 返回进程共享的结构化日志实例。
func L() *zap.Logger { return production() }

// MaskEmail 仅保留脱敏后的用户名与域名。
func MaskEmail(email string) string {
	local, domain, ok := strings.Cut(strings.TrimSpace(email), "@")
	if !ok || local == "" || domain == "" || strings.ContainsAny(domain, "@ \r\n\t") {
		return "***"
	}
	return MaskUsername(local) + "@" + domain
}

// MaskUsername 最多保留两个完整字符。
func MaskUsername(u string) string {
	chars := []rune(strings.TrimSpace(u))
	switch len(chars) {
	case 0:
		return "***"
	case 1, 2:
		return string(chars[:1]) + "***"
	default:
		return string(chars[:2]) + "***"
	}
}
