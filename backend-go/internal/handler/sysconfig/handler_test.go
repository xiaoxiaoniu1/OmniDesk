package sysconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	sysconfigsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/sysconfig"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type stubVerifier struct {
	admins map[string]*port.AdminIdentity
}

func (s *stubVerifier) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	if id, ok := s.admins[token]; ok {
		return id, nil
	}
	return nil, errcode.Unauthorized("invalid")
}

func (s *stubVerifier) VerifyCustomerAccessToken(_ context.Context, _ string) (*port.CustomerIdentity, error) {
	return nil, errcode.Unauthorized("invalid")
}

func TestSysConfigHTTPHandlers(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := sysconfigsvc.NewService(env.DB)
	h := NewHandler(svc)
	verifier := &stubVerifier{
		admins: map[string]*port.AdminIdentity{
			"admin-tok": {UserID: "u_admin", Nickname: "Admin", Access: "admin"},
			"staff-tok": {UserID: "u_staff", Nickname: "Staff", Access: "staff"},
		},
	}

	r := gin.New()
	h.RegisterRoutes(r, verifier)

	// 1. 未登录 401 & 非管理员访问欢迎语 403
	if w := doReq(r, http.MethodGet, "/api/admin/config/welcome", nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
	if w := doReq(r, http.MethodGet, "/api/admin/config/welcome", nil, "staff-tok"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin welcome access, got %d", w.Code)
	}

	// 2. PUT & GET /api/admin/config/welcome
	wPut := doReq(r, http.MethodPut, "/api/admin/config/welcome", map[string]any{
		"welcome_message": "自定义欢迎语测试",
	}, "admin-tok")
	if wPut.Code != http.StatusOK {
		t.Fatalf("PUT welcome status=%d body=%s", wPut.Code, wPut.Body.String())
	}
	wGet := doReq(r, http.MethodGet, "/api/admin/config/welcome", nil, "admin-tok")
	var welcomeResp struct {
		Code string `json:"code"`
		Data struct {
			WelcomeMessage          *string `json:"welcome_message"`
			EffectiveWelcomeMessage string  `json:"effective_welcome_message"`
			UsingDefault            bool    `json:"using_default"`
			UpdatedBy               *string `json:"updated_by"`
			UpdatedAt               *string `json:"updated_at"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wGet.Body.Bytes(), &welcomeResp)
	if welcomeResp.Code != errcode.CodeSuccess || welcomeResp.Data.UsingDefault || welcomeResp.Data.EffectiveWelcomeMessage != "自定义欢迎语测试" {
		t.Fatalf("unexpected welcome GET response: %s", wGet.Body.String())
	}

	// 空请求体 PUT 恢复默认
	wEmpty := doReq(r, http.MethodPut, "/api/admin/config/welcome", nil, "admin-tok")
	_ = json.Unmarshal(wEmpty.Body.Bytes(), &welcomeResp)
	if !welcomeResp.Data.UsingDefault {
		t.Fatalf("expected empty PUT body to reset welcome to default: %s", wEmpty.Body.String())
	}

	// 3. PUT & GET /api/admin/config/dialog
	wDialogPut := doReq(r, http.MethodPut, "/api/admin/config/dialog", map[string]any{
		"agent_session_ttl_hours": 10,
		"human_session_ttl_hours": nil,
	}, "admin-tok")
	if wDialogPut.Code != http.StatusOK {
		t.Fatalf("PUT dialog status=%d body=%s", wDialogPut.Code, wDialogPut.Body.String())
	}
	var dialogResp struct {
		Code string `json:"code"`
		Data struct {
			AgentSessionTTLHours *int `json:"agent_session_ttl_hours"`
			HumanSessionTTLHours *int `json:"human_session_ttl_hours"`
			AgentEffectiveHours  int  `json:"agent_effective_hours"`
			HumanEffectiveHours  int  `json:"human_effective_hours"`
			AgentDefaultHours    int  `json:"agent_default_hours"`
			HumanDefaultHours    int  `json:"human_default_hours"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wDialogPut.Body.Bytes(), &dialogResp)
	if dialogResp.Data.AgentEffectiveHours != 10 || dialogResp.Data.HumanEffectiveHours != 24 ||
		dialogResp.Data.AgentDefaultHours != 13 || dialogResp.Data.HumanDefaultHours != 24 {
		t.Fatalf("unexpected dialog response: %s", wDialogPut.Body.String())
	}
}

func doReq(r http.Handler, method, path string, payload any, token string) *httptest.ResponseRecorder {
	var buf []byte
	if payload != nil {
		buf, _ = json.Marshal(payload)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(buf))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
