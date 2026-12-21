package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func concurrent(n int, f func(int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for j := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			f(j)
		}()
	}
	close(start)
	wg.Wait()
}

func TestConcurrentCodeIssueAndConsumption(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{})
	ctx := t.Context()
	const email = "code@example.org"
	var sent, accepted atomic.Int32
	svc.SetMailSender(func(context.Context, string, string, string) error {
		sent.Add(1)
		return nil
	})
	concurrent(12, func(_ int) {
		if svc.SendAdminCode(ctx, email) == nil {
			accepted.Add(1)
		}
	})
	if sent.Load() != 1 || accepted.Load() != 1 {
		t.Fatalf("sent=%d accepted=%d", sent.Load(), accepted.Load())
	}
	code, err := env.MiniRedis.Get("admin:login:code:" + email)
	if err != nil {
		t.Fatal(err)
	}
	var successes atomic.Int32
	concurrent(12, func(_ int) {
		if _, err := svc.AdminLogin(ctx, email, code, ""); err == nil {
			successes.Add(1)
		}
	})
	if successes.Load() != 1 {
		t.Fatalf("successful redemptions=%d", successes.Load())
	}
}

func TestOTPPolicyAndCancelledSend(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{})
	domains := []string{" Example.org "}
	svc.SetAdminDomainPolicy(false, domains)
	domains[0] = "other.org"
	if svc.SendAdminCode(t.Context(), "user@other.org") == nil {
		t.Fatal("caller modified policy")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc.SetMailSender(func(context.Context, string, string, string) error { cancel(); return context.Canceled })
	const email = "user@example.org"
	if !errors.Is(svc.SendAdminCode(ctx, email), context.Canceled) {
		t.Fatal("expected cancelled mail")
	}
	svc.SetMailSender(func(context.Context, string, string, string) error { return nil })
	if err := svc.SendAdminCode(t.Context(), email); err != nil {
		t.Fatal(err)
	}
	code, err := env.MiniRedis.Get("admin:login:code:" + email)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AdminLogin(t.Context(), email, code, ""); err == nil {
		t.Fatal("registration disabled")
	}
}

func TestConcurrentRefreshLogoutAndDomainIsolation(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{Customer: config.CustomerAuthConfig{SessionTTLSeconds: 12, AccessTokenTTLSeconds: 6}})
	ctx := t.Context()
	user := model.CustomerUser{UserID: "same", Username: "user", Status: StatusEnabled}
	if err := env.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.DB.Create(&model.AdminUser{UserID: user.UserID, Email: "user@example.org", Status: StatusEnabled}).Error; err != nil {
		t.Fatal(err)
	}
	pair, err := svc.customer.issue(ctx, user.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifyAdminAccessToken(ctx, pair.access); err == nil || svc.RefreshAdminAccessToken(ctx, pair.session) != "" {
		t.Fatal("customer credentials accepted in admin domain")
	}
	svc.AdminLogout(ctx, pair.session, pair.access)
	env.MiniRedis.FastForward(7 * time.Second)
	if _, ok := svc.CustomerAccessTokenRemaining(ctx, pair.access); ok {
		t.Fatal("expired access accepted")
	}
	var results [12]*CustomerRefreshResult
	concurrent(len(results), func(j int) { results[j] = svc.RefreshCustomerAccessToken(ctx, pair.session) })
	for _, r := range results {
		if r == nil || r.AccessToken == "" || r.AccessToken == pair.access || r.AccessToken != results[0].AccessToken {
			t.Fatal("concurrent refresh did not converge")
		}
	}
	fresh := results[0].AccessToken
	if ttl, ok := svc.CustomerAccessTokenRemaining(ctx, fresh); !ok || ttl != 5*time.Second {
		t.Fatalf("remaining=%v, valid=%t", ttl, ok)
	}
	if ttl := env.MiniRedis.TTL("api:customer:session:" + pair.session); ttl != 5*time.Second {
		t.Fatalf("session TTL=%v", ttl)
	}
	env.MiniRedis.FastForward(4 * time.Second)
	concurrent(len(results), func(j int) {
		if j == 0 {
			svc.CustomerLogout(ctx, pair.session, "")
			return
		}
		results[j] = svc.RefreshCustomerAccessToken(ctx, pair.session)
	})
	if svc.RefreshCustomerAccessToken(ctx, pair.session) != nil || len(env.MiniRedis.Keys()) != 0 {
		t.Fatal("refresh resurrected a logged-out session")
	}
}

func TestSingleSessionAndWSTicket(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{})
	ctx := t.Context()
	const uid = "staff"
	if err := env.DB.Create(&model.AdminUser{UserID: uid, Email: "test@example.org", Status: StatusEnabled}).Error; err != nil {
		t.Fatal(err)
	}
	var issued [8]tokens
	concurrent(len(issued), func(j int) {
		var err error
		issued[j], err = svc.admin.issue(ctx, uid)
		if err != nil {
			t.Error(err)
		}
	})
	var current tokens
	for _, pair := range issued {
		if _, ok := svc.AdminAccessTokenRemaining(ctx, pair.access); ok {
			if current.access != "" {
				t.Fatal("multiple active sessions")
			}
			current = pair
		} else {
			svc.AdminLogout(ctx, pair.session, pair.access)
		}
	}
	if current.access == "" || len(env.MiniRedis.Keys()) != 3 {
		t.Fatal("unexpected active session or stale keys")
	}
	ws := im.NewTicketService(nil, env.RDB, svc)
	ticket, err := ws.Issue(ctx, port.ActorStaff, uid, current.access)
	if err != nil {
		t.Fatal(err)
	}
	if typ := env.MiniRedis.Type("im:ticket:" + ticket.Ticket); typ != "string" {
		t.Fatalf("ticket type=%s", typ)
	}
	var successes atomic.Int32
	concurrent(10, func(_ int) {
		consumed, err := ws.ConsumeTicket(ctx, ticket.Ticket)
		if err == nil && consumed.ActorID == uid && consumed.AuthRef == current.access {
			successes.Add(1)
		}
	})
	if successes.Load() != 1 {
		t.Fatalf("ticket redemptions=%d", successes.Load())
	}
	svc.RevokeAdminUserSession(ctx, uid)
	_, err = svc.VerifyAdminAccessToken(ctx, current.access)
	var biz *errcode.BizError
	if !errors.As(err, &biz) || biz.Code != errcode.CodeUnauthorized || len(env.MiniRedis.Keys()) != 0 {
		t.Fatal("revoked credentials still active")
	}
}

func TestRegistrationRaceUsesStoredPassword(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{})
	ctx := t.Context()
	passwords := [2]string{"first-password", "second-password"}
	var results [2]*CustomerLoginResult
	var failures [2]error
	concurrent(2, func(j int) {
		results[j], failures[j] = svc.CustomerLogin(ctx, "same_user", passwords[j])
	})
	var stored model.CustomerUser
	if err := env.DB.Where("username = ?", "same_user").Take(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for j, password := range passwords {
		if VerifyPassword(password, stored.PasswordHash) {
			if failures[j] != nil || results[j] == nil || results[j].UserID != stored.UserID {
				t.Fatalf("registering user failed: %v", failures[j])
			}
		} else {
			var biz *errcode.BizError
			if results[j] != nil || !errors.As(failures[j], &biz) || biz.Code != errcode.CodeIllegalParameter {
				t.Fatal("concurrent login must verify the registered password")
			}
		}
	}
}

func TestStaleMailFailureCannotDeleteNewCode(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{})
	ctx := t.Context()
	const email = "resend@example.org"
	svc.SetMailSender(func(context.Context, string, string, string) error {
		previous, err := env.MiniRedis.Get("admin:login:code:" + email)
		if err != nil {
			t.Fatal(err)
		}
		env.MiniRedis.FastForward(61 * time.Second)
		svc.SetMailSender(func(context.Context, string, string, string) error { return nil })
		if err := svc.SendAdminCode(ctx, email); err != nil {
			t.Fatal(err)
		}
		// 即使重发的数字碰巧相同，迟到的回滚也不能删除新一轮凭据。
		if err := env.MiniRedis.Set("admin:login:code:"+email, previous); err != nil {
			t.Fatal(err)
		}
		return errors.New("first delivery failed")
	})
	if err := svc.SendAdminCode(ctx, email); err == nil {
		t.Fatal("first send unexpectedly succeeded")
	}
	code, err := env.MiniRedis.Get("admin:login:code:" + email)
	if err != nil || !env.MiniRedis.Exists("admin:login:cooldown:"+email) {
		t.Fatal("late failure erased new code")
	}
	if _, err := svc.AdminLogin(ctx, email, code, ""); err != nil {
		t.Fatal(err)
	}
}

func TestSessionBindingMismatch(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, env.RDB, config.AuthConfig{})
	ctx := t.Context()
	const uid = "staff"
	if err := env.DB.Create(&model.AdminUser{UserID: uid, Email: "staff@example.org", Status: StatusEnabled}).Error; err != nil {
		t.Fatal(err)
	}
	a, err := svc.admin.issue(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.admin.issue(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	// 错误的会话指针不能用来续签，也不能在登出时误删别人的短令牌。
	if err := env.RDB.Set(ctx, "admin:session:"+a.session, uid+"|"+b.access, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifyAdminAccessToken(ctx, a.access); err == nil {
		t.Fatal("accepted mismatched access")
	}
	if svc.RefreshAdminAccessToken(ctx, a.session) != "" {
		t.Fatal("refreshed mismatched session")
	}
	svc.AdminLogout(ctx, a.session, "")
	if owner, _, err := svc.admin.verify(ctx, b.access); err != nil || owner != "other" {
		t.Fatal("wrong access revoked")
	}
}
