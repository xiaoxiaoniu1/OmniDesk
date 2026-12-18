package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"golang.org/x/crypto/pbkdf2"
)

func TestPBKDF2StandardVectorVerification(t *testing.T) {
	// 构造 PBKDF2-HMAC-SHA256 固定测试向量（120000 轮迭代、16 字节盐、256-bit 密钥、Base64URL 无填充）：
	salt := []byte("0123456789abcdef")
	raw := "OmniDesk#2026!"
	key := pbkdf2.Key([]byte(raw), salt, 120000, 32, sha256.New)
	storedVector := fmt.Sprintf("pbkdf2:120000:%s:%s",
		base64.RawURLEncoding.EncodeToString(salt),
		base64.RawURLEncoding.EncodeToString(key),
	)

	if !VerifyPassword(raw, storedVector) {
		t.Fatalf("expected PBKDF2 hash vector to verify")
	}
	if VerifyPassword("wrong-password", storedVector) {
		t.Fatalf("expected wrong password to fail verification")
	}

	generated, err := HashPassword(raw)
	if err != nil {
		t.Fatalf("HashPassword error: %v", err)
	}
	if !VerifyPassword(raw, generated) {
		t.Fatalf("expected generated hash to verify")
	}
	if VerifyPassword(raw, "bcrypt:10:abc:def") || VerifyPassword(raw, "pbkdf2:0:abc:def") || VerifyPassword(raw, "malformed") {
		t.Fatalf("expected malformed stored hashes to return false")
	}
}

func TestAdminOTPLoginRefreshDedupAndLogout(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{})
	ctx := context.Background()

	// 1. 开发模式（SMTPPass 为空）发送验证码并写入 Redis
	email := "  Alice@Example.com "
	if err := svc.SendAdminCode(ctx, email); err != nil {
		t.Fatalf("SendAdminCode failed: %v", err)
	}
	// 冷却期内重复发送必须拦截
	if err := svc.SendAdminCode(ctx, email); err == nil {
		t.Fatalf("expected cooldown error on immediate resend")
	}

	code, err := env.MiniRedis.Get("admin:login:code:alice@example.com")
	if err != nil || len(code) != 6 {
		t.Fatalf("expected 6-digit OTP in redis, got %q err=%v", code, err)
	}

	// 2. 登录成功并自动创建 admin_user
	loginRes, err := svc.AdminLogin(ctx, email, code, "")
	if err != nil {
		t.Fatalf("AdminLogin failed: %v", err)
	}
	if loginRes.Type != "email" || loginRes.Access != "admin" || loginRes.AccessToken == "" || loginRes.SessionToken == "" {
		t.Fatalf("unexpected login result: %+v", loginRes)
	}

	// 同一验证码二次重放必须失败
	if _, err := svc.AdminLogin(ctx, email, code, "email"); err == nil {
		t.Fatalf("expected replay OTP login to fail")
	}

	// 3. VerifyAdminAccessToken 校验通过
	identity, err := svc.VerifyAdminAccessToken(ctx, loginRes.AccessToken)
	if err != nil {
		t.Fatalf("VerifyAdminAccessToken failed: %v", err)
	}
	if identity.Email != "alice@example.com" || identity.Nickname != "alice" || identity.Access != "admin" {
		t.Fatalf("unexpected identity: %+v", identity)
	}

	// 4. 刷新短令牌 + 3 秒窗口内复用同一新短令牌（防并发互踢）
	refreshed1 := svc.RefreshAdminAccessToken(ctx, loginRes.SessionToken)
	if refreshed1 == "" || refreshed1 == loginRes.AccessToken {
		t.Fatalf("expected rotated access token, got %q", refreshed1)
	}
	// 旧短令牌立即失效
	if _, err := svc.VerifyAdminAccessToken(ctx, loginRes.AccessToken); err == nil {
		t.Fatalf("expected old access token to be revoked after refresh")
	}
	// 3 秒防抖窗口内再次刷新应复用 refreshed1
	refreshed2 := svc.RefreshAdminAccessToken(ctx, loginRes.SessionToken)
	if refreshed2 != refreshed1 {
		t.Fatalf("expected 3s dedup window to reuse %q, got %q", refreshed1, refreshed2)
	}
	// 快进超过 3 秒后再次刷新则旋转出新短令牌
	env.MiniRedis.FastForward(4 * time.Second)
	refreshed3 := svc.RefreshAdminAccessToken(ctx, loginRes.SessionToken)
	if refreshed3 == "" || refreshed3 == refreshed2 {
		t.Fatalf("expected new access token after 3s dedup window, got %q", refreshed3)
	}

	// 5. 无 Cookie 仅凭 Bearer 短令牌兜底登出，长会话与短令牌一并失效
	svc.AdminLogout(ctx, "", refreshed3)
	if _, err := svc.VerifyAdminAccessToken(ctx, refreshed3); err == nil {
		t.Fatalf("expected access token invalid after logout")
	}
	if tok := svc.RefreshAdminAccessToken(ctx, loginRes.SessionToken); tok != "" {
		t.Fatalf("expected session invalid after logout, got %q", tok)
	}
}

func TestAdminOTPBruteForceAndMailRollback(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{
		Admin: config.AdminAuthConfig{CodeMaxAttempts: 3},
	})
	ctx := context.Background()

	// 1. 邮件发送失败时必须回滚验证码与冷却键，允许立刻重试
	svc.SetMailSender(func(ctx context.Context, toEmail, subject, body string) error {
		return errcode.Internal("smtp broken")
	})
	if err := svc.SendAdminCode(ctx, "bob@example.com"); err == nil {
		t.Fatalf("expected mail error")
	}
	if env.MiniRedis.Exists("admin:login:code:bob@example.com") || env.MiniRedis.Exists("admin:login:cooldown:bob@example.com") {
		t.Fatalf("expected code & cooldown keys rolled back on mail send failure")
	}

	// 2. 恢复发信并验证连续输错 3 次直接作废验证码
	svc.SetMailSender(func(ctx context.Context, toEmail, subject, body string) error {
		return nil
	})
	if err := svc.SendAdminCode(ctx, "bob@example.com"); err != nil {
		t.Fatalf("SendAdminCode retry failed: %v", err)
	}
	realCode, _ := env.MiniRedis.Get("admin:login:code:bob@example.com")
	for i := 0; i < 3; i++ {
		_, _ = svc.AdminLogin(ctx, "bob@example.com", "000000", "email")
	}
	if env.MiniRedis.Exists("admin:login:code:bob@example.com") {
		t.Fatalf("expected OTP deleted after reaching max attempts")
	}
	if _, err := svc.AdminLogin(ctx, "bob@example.com", realCode, "email"); err == nil {
		t.Fatalf("expected real OTP to fail after brute-force invalidation")
	}
}

func TestCustomerAutoRegisterLockoutRefreshAndDisable(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{})
	ctx := context.Background()

	// 1. 首次登录自动注册并签发长短令牌
	res1, err := svc.CustomerLogin(ctx, "  Test_User01 ", "secret123")
	if err != nil {
		t.Fatalf("CustomerLogin auto-register failed: %v", err)
	}
	if res1.Username != "test_user01" || res1.AccessToken == "" || res1.SessionToken == "" {
		t.Fatalf("unexpected customer login result: %+v", res1)
	}

	// 2. 同账号二次登录互踢：旧短令牌失效
	res2, err := svc.CustomerLogin(ctx, "test_user01", "secret123")
	if err != nil {
		t.Fatalf("CustomerLogin second login failed: %v", err)
	}
	if _, err := svc.VerifyCustomerAccessToken(ctx, res1.AccessToken); err == nil {
		t.Fatalf("expected first session access token to be kicked out")
	}
	cust, err := svc.VerifyCustomerAccessToken(ctx, res2.AccessToken)
	if err != nil || cust.UserID != res1.UserID {
		t.Fatalf("VerifyCustomerAccessToken failed: %v", err)
	}

	// 3. 连续 5 次输错密码触发 5 分钟防爆破锁
	for i := 0; i < 5; i++ {
		_, err := svc.CustomerLogin(ctx, "test_user01", "wrongpass")
		if err == nil {
			t.Fatalf("expected wrong password error")
		}
	}
	// 锁定期内即使输入正确密码也必须被拦截
	_, lockErr := svc.CustomerLogin(ctx, "test_user01", "secret123")
	var bizErr *errcode.BizError
	if !errors.As(lockErr, &bizErr) || bizErr.Code != errcode.CodeIllegalParameter {
		t.Fatalf("expected lockout B0001 error, got %v", lockErr)
	}

	// 快进解锁后恢复可登录
	env.MiniRedis.FastForward(301 * time.Second)
	res3, err := svc.CustomerLogin(ctx, "test_user01", "secret123")
	if err != nil {
		t.Fatalf("expected login to succeed after lock expires: %v", err)
	}

	// 4. 刷新短令牌 + 禁用账号立即失效
	ref := svc.RefreshCustomerAccessToken(ctx, res3.SessionToken)
	if ref == nil || ref.AccessToken == "" {
		t.Fatalf("expected valid customer refresh result")
	}
	if err := env.DB.Model(&model.CustomerUser{}).Where("user_id = ?", res3.UserID).Update("status", StatusDisabled).Error; err != nil {
		t.Fatalf("disable user: %v", err)
	}
	if _, err := svc.VerifyCustomerAccessToken(ctx, ref.AccessToken); err == nil {
		t.Fatalf("expected disabled customer access token to fail verification")
	}
	if svc.RefreshCustomerAccessToken(ctx, res3.SessionToken) != nil {
		t.Fatalf("expected disabled customer refresh to return nil")
	}
}
