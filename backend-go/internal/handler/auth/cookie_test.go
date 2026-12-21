package auth

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	authsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/auth"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestSecureCookieAndDomainIsolation(t *testing.T) {
	env := testutil.NewEnv(t)
	cfg := config.AuthConfig{Admin: config.AdminAuthConfig{SessionCookieName: "secure_admin", SessionCookieSecure: true, SessionTTLSeconds: 120}}
	svc := authsvc.NewService(env.DB, env.RDB, cfg)
	r := gin.New()
	NewHandler(svc).RegisterRoutes(r)
	const email = "user@example.org"
	if err := svc.SendAdminCode(t.Context(), email); err != nil {
		t.Fatal(err)
	}
	code, err := env.MiniRedis.Get("admin:login:code:" + email)
	if err != nil {
		t.Fatal(err)
	}
	login := performJSON(r, http.MethodPost, "/api/login/account", map[string]string{"email": email, "captcha": code}, "", nil)
	cookies := login.Result().Cookies()
	if len(cookies) != 2 || cookies[0].MaxAge != -1 || cookies[1].Name != "secure_admin" || cookies[1].MaxAge != 120 || !cookies[1].Secure || !cookies[1].HttpOnly || cookies[1].SameSite != http.SameSiteLaxMode {
		t.Fatal("wrong secure cookie policy")
	}
	if w := performJSON(r, http.MethodPost, "/api/login/refresh", nil, "", cookies); w.Code != 200 {
		t.Fatal("legacy cookie shadowed active session")
	}
	for _, tc := range []struct {
		path   string
		data   any
		status int
		code   string
	}{
		{"/api/client/login/refresh", nil, 401, "B0002"},
		{"/api/login/account", true, 200, "B0001"},
		{"/api/client/login/account", true, 200, "B0001"},
		{"/api/login/captcha", true, 200, "B0001"},
	} {
		w := performJSON(r, http.MethodPost, tc.path, tc.data, "", []*http.Cookie{{Name: "customer_session", Value: cookies[1].Value}})
		var body response.Body
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body.Code != tc.code || body.Data != nil {
			t.Errorf("%s: HTTP %d code %s err %v", tc.path, w.Code, body.Code, err)
		}
	}
}
