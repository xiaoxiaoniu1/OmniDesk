package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/pbkdf2"
)

const (
	pbkdf2Algorithm     = "pbkdf2"
	pbkdf2Iterations    = 120000
	pbkdf2MaxIterations = 1000000
	pbkdf2SaltBytes     = 16
	pbkdf2KeyBytes      = 32 // 256-bit 派生密钥长度
)

// HashPassword 使用 PBKDF2-HMAC-SHA256 生成高强度加盐密码摘要。
// 格式：pbkdf2:120000:<base64url-no-pad-salt>:<base64url-no-pad-key>
func HashPassword(raw string) (string, error) {
	salt := make([]byte, pbkdf2SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	derived := pbkdf2.Key([]byte(raw), salt, pbkdf2Iterations, pbkdf2KeyBytes, sha256.New)
	return fmt.Sprintf("%s:%d:%s:%s",
		pbkdf2Algorithm,
		pbkdf2Iterations,
		base64.RawURLEncoding.EncodeToString(salt),
		base64.RawURLEncoding.EncodeToString(derived),
	), nil
}

// VerifyPassword 校验明文密码与库存 PBKDF2 摘要是否一致；格式损坏时安全返回 false。
func VerifyPassword(raw, stored string) bool {
	if stored == "" {
		return false
	}
	parts := strings.Split(stored, ":")
	if len(parts) != 4 || parts[0] != pbkdf2Algorithm {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < 1 || iterations > pbkdf2MaxIterations {
		return false
	}
	salt, err := decodeBase64URL(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	expected, err := decodeBase64URL(parts[3])
	if err != nil || len(expected) == 0 {
		return false
	}
	actual := pbkdf2.Key([]byte(raw), salt, iterations, pbkdf2KeyBytes, sha256.New)
	return subtle.ConstantTimeCompare(expected, actual) == 1
}

func decodeBase64URL(val string) ([]byte, error) {
	trimmed := strings.TrimRight(val, "=")
	return base64.RawURLEncoding.DecodeString(trimmed)
}
