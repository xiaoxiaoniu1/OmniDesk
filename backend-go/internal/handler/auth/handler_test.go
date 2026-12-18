package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	authsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/auth"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func setupAuthRouter(t *testing.T) (*gin.Engine, *testutil.Env) {
	t.Helper()
	env := testutil.NewEnv(t)
	svc := authsvc.NewService(env.DB, env.RDB, config.AuthConfig{})
	h := NewHandler(svc)
	r := gin.New()
	h.RegisterRoutes(r)
	return r, env
}

func TestAdminHTTPAuthLifecycleAndCookies(t *testing.T) {
	r, env := setupAuthRouter(t)

	// 1. POST /api/login/captcha
	w := performJSON(r, http.MethodPost, "/api/login/captcha", map[string]any{"email": "admin@omnidesk.io"}, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("captcha status=%d body=%s", w.Code, w.Body.String())
	}
	otp, err := env.MiniRedis.Get("admin:login:code:admin@omnidesk.io")
	if err != nil {
		t.Fatalf("get otp: %v", err)
	}

	// 2. POST /api/login/account -> 核对 JSON 字段与双 Set-Cookie 头（清理 /api + 写入 /api/login）
	w = performJSON(r, http.MethodPost, "/api/login/account", map[string]any{
		"email":   "admin@omnidesk.io",
		"captcha": otp,
		"type":    "email",
	}, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", w.Code, w.Body.String())
	}
	var loginBody struct {
		Code string `json:"code"`
		Data struct {
			Type             string `json:"type"`
			CurrentAuthority string `json:"currentAuthority"`
			AccessToken      string `json:"accessToken"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &loginBody); err != nil {
		t.Fatalf("unmarshal login response: %v", err)
	}
	if loginBody.Code != errcode.CodeSuccess || loginBody.Data.AccessToken == "" || loginBody.Data.CurrentAuthority != "admin" {
		t.Fatalf("unexpected login body: %s", w.Body.String())
	}

	rawSetCookies := w.Result().Header.Values("Set-Cookie")
	if len(rawSetCookies) != 2 {
		t.Fatalf("expected 2 Set-Cookie headers (legacy clear + /api/login), got %v", rawSetCookies)
	}
	if !strings.Contains(rawSetCookies[0], "Path=/api;") || !strings.Contains(rawSetCookies[0], "Max-Age=0") {
		t.Fatalf("expected legacy /api clear cookie first, got %q", rawSetCookies[0])
	}
	if !strings.Contains(rawSetCookies[1], "Path=/api/login") ||
		!strings.Contains(rawSetCookies[1], "HttpOnly") ||
		!strings.Contains(rawSetCookies[1], "SameSite=Lax") {
		t.Fatalf("expected /api/login HttpOnly SameSite=Lax cookie, got %q", rawSetCookies[1])
	}

	var sessionCookie *http.Cookie
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "admin_session" && ck.Path == "/api/login" && ck.Value != "" {
			sessionCookie = ck
		}
	}
	if sessionCookie == nil {
		t.Fatalf("admin_session cookie not found")
	}

	// 3. GET /api/currentUser（无令牌 -> 401，带 Bearer -> 返回 userid/name/email/access）
	wUnauth := performJSON(r, http.MethodGet, "/api/currentUser", nil, "", nil)
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", wUnauth.Code)
	}
	wUser := performJSON(r, http.MethodGet, "/api/currentUser", nil, loginBody.Data.AccessToken, nil)
	if wUser.Code != http.StatusOK {
		t.Fatalf("currentUser status=%d body=%s", wUser.Code, wUser.Body.String())
	}
	var userBody struct {
		Code string `json:"code"`
		Data struct {
			Userid string `json:"userid"`
			Name   string `json:"name"`
			Email  string `json:"email"`
			Access string `json:"access"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wUser.Body.Bytes(), &userBody)
	if userBody.Data.Userid == "" || userBody.Data.Email != "admin@omnidesk.io" || userBody.Data.Access != "admin" {
		t.Fatalf("unexpected currentUser payload: %s", wUser.Body.String())
	}

	// 4. POST /api/login/refresh（无 Cookie -> 401，带 Cookie -> 返回新 accessToken）
	wNoCookie := performJSON(r, http.MethodPost, "/api/login/refresh", nil, "", nil)
	if wNoCookie.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 refresh without cookie, got %d", wNoCookie.Code)
	}
	wRef := performJSON(r, http.MethodPost, "/api/login/refresh", nil, "", []*http.Cookie{sessionCookie})
	if wRef.Code != http.StatusOK {
		t.Fatalf("refresh status=%d body=%s", wRef.Code, wRef.Body.String())
	}
	var refBody struct {
		Code string `json:"code"`
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wRef.Body.Bytes(), &refBody)
	if refBody.Data.AccessToken == "" {
		t.Fatalf("expected refreshed accessToken: %s", wRef.Body.String())
	}

	// 5. POST /api/login/outLogin -> 清理双路径 Cookie 并吊销会话
	wOut := performJSON(r, http.MethodPost, "/api/login/outLogin", nil, refBody.Data.AccessToken, []*http.Cookie{sessionCookie})
	if wOut.Code != http.StatusOK {
		t.Fatalf("logout status=%d", wOut.Code)
	}
	if len(wOut.Result().Header.Values("Set-Cookie")) != 2 {
		t.Fatalf("expected 2 clear Set-Cookie headers on logout")
	}
	wAfterOut := performJSON(r, http.MethodGet, "/api/currentUser", nil, refBody.Data.AccessToken, nil)
	if wAfterOut.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", wAfterOut.Code)
	}
}

func TestCustomerHTTPAuthLifecycleAndCookies(t *testing.T) {
	r, _ := setupAuthRouter(t)

	// 1. POST /api/client/login/account
	w := performJSON(r, http.MethodPost, "/api/client/login/account", map[string]any{
		"username": "feishu_user",
		"password": "password123",
	}, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("customer login status=%d body=%s", w.Code, w.Body.String())
	}
	var loginBody struct {
		Code string `json:"code"`
		Data struct {
			UserID      string `json:"user_id"`
			Username    string `json:"username"`
			Nickname    string `json:"nickname"`
			AccessToken string `json:"access_token"`
			ExpiresAt   int64  `json:"expires_at"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &loginBody)
	if loginBody.Code != errcode.CodeSuccess || loginBody.Data.UserID == "" || loginBody.Data.AccessToken == "" || loginBody.Data.ExpiresAt <= 0 {
		t.Fatalf("unexpected customer login body: %s", w.Body.String())
	}

	rawCookies := w.Result().Header.Values("Set-Cookie")
	if len(rawCookies) != 2 ||
		!strings.Contains(rawCookies[0], "Path=/api/client;") ||
		!strings.Contains(rawCookies[1], "Path=/api/client/login") {
		t.Fatalf("unexpected customer Set-Cookie headers: %v", rawCookies)
	}

	var custCookie *http.Cookie
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "customer_session" && ck.Path == "/api/client/login" && ck.Value != "" {
			custCookie = ck
		}
	}
	if custCookie == nil {
		t.Fatalf("customer_session cookie missing")
	}

	// 2. POST /api/client/login/refresh
	wRef := performJSON(r, http.MethodPost, "/api/client/login/refresh", nil, "", []*http.Cookie{custCookie})
	if wRef.Code != http.StatusOK {
		t.Fatalf("customer refresh status=%d body=%s", wRef.Code, wRef.Body.String())
	}
	var refBody struct {
		Code string `json:"code"`
		Data struct {
			AccessToken string `json:"access_token"`
			ExpiresAt   int64  `json:"expires_at"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wRef.Body.Bytes(), &refBody)
	if refBody.Data.AccessToken == "" || refBody.Data.ExpiresAt <= 0 {
		t.Fatalf("unexpected customer refresh body: %s", wRef.Body.String())
	}

	// 3. POST /api/client/login/outLogin -> 之后再刷新必须返回 401
	wOut := performJSON(r, http.MethodPost, "/api/client/login/outLogin", nil, refBody.Data.AccessToken, []*http.Cookie{custCookie})
	if wOut.Code != http.StatusOK {
		t.Fatalf("customer logout status=%d", wOut.Code)
	}
	wRefAfter := performJSON(r, http.MethodPost, "/api/client/login/refresh", nil, "", []*http.Cookie{custCookie})
	if wRefAfter.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on refresh after logout, got %d", wRefAfter.Code)
	}
}

func performJSON(r http.Handler, method, path string, payload any, bearer string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	var bodyReader *bytes.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		bodyReader = bytes.NewReader(b)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, ck := range cookies {
		req.AddCookie(ck)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
