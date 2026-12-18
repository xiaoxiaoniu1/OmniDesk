package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/app"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestFullApplicationAssemblyAndEndToEndRoutes(t *testing.T) {
	env := testutil.NewEnv(t)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("load default config: %v", err)
	}
	cfg.Kafka.Enabled = false

	application, err := app.New(cfg, env.DB, env.RDB, nil)
	if err != nil {
		t.Fatalf("assemble full application: %v", err)
	}
	defer application.Shutdown(context.Background())

	// 1. 验证健康检查
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	application.Router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, body = %s", w.Code, w.Body.String())
	}

	// 2. 验证未登录访问管理端接口返回 HTTP 401
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/currentUser", nil)
	application.Router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/currentUser expected 401, got %d", w.Code)
	}

	// 3. 验证客户自动注册登录 + 打开 IM 会话全链路无路由冲突且正常落库
	loginPayload, _ := json.Marshal(map[string]string{
		"username": "e2e_customer",
		"password": "Password123!",
	})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/client/login/account", bytes.NewReader(loginPayload))
	req.Header.Set("Content-Type", "application/json")
	application.Router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("customer login failed: status=%d body=%s", w.Code, w.Body.String())
	}

	var loginResp struct {
		Code string `json:"code"`
		Data struct {
			AccessToken string `json:"access_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("unmarshal login response: %v", err)
	}
	if loginResp.Code != "0000" || loginResp.Data.AccessToken == "" {
		t.Fatalf("unexpected login response: %s", w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/client/im/conversation", nil)
	req.Header.Set("Authorization", "Bearer "+loginResp.Data.AccessToken)
	application.Router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("open conversation failed: status=%d body=%s", w.Code, w.Body.String())
	}
}
