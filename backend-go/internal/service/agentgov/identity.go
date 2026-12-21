package agentgov

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"unicode/utf8"
)

// NormalizeOperationID 将超长 operationId 压缩为“前缀 + SHA256 短指纹”，避免截断碰撞。
func NormalizeOperationID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= maxOperationIDLen {
		return trimmed
	}
	digest := DigestHex(trimmed)
	suffix := ":" + digest[:12]
	prefixLen := maxOperationIDLen - len(suffix)
	for prefixLen > 0 && !utf8.RuneStart(trimmed[prefixLen]) {
		prefixLen--
	}
	return trimmed[:prefixLen] + suffix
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
	for i := range s {
		if maxLen == 0 {
			return s[:i]
		}
		maxLen--
	}
	return s
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
