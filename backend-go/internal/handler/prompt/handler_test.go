package prompt

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	promptsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/prompt"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type mockVerifier struct{}

func (mockVerifier) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	if token == "admin-token" {
		return &port.AdminIdentity{UserID: "u_1", Nickname: "Admin", Access: "admin"}, nil
	}
	if token == "guest-token" {
		return &port.AdminIdentity{UserID: "u_2", Nickname: "Guest", Access: "viewer"}, nil
	}
	return nil, errcode.Unauthorized("invalid")
}

func (mockVerifier) VerifyCustomerAccessToken(_ context.Context, _ string) (*port.CustomerIdentity, error) {
	return nil, errcode.Unauthorized("invalid")
}

func TestPromptHTTPHandlers(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := promptsvc.NewService(env.DB)
	h := NewHandler(svc)
	r := gin.New()
	h.RegisterRoutes(r, mockVerifier{})

	// 1. 权限校验：401 与 403
	if w := sendPromptReq(r, http.MethodGet, "/api/admin/system/prompts", nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
	if w := sendPromptReq(r, http.MethodGet, "/api/admin/system/prompts", nil, "guest-token"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", w.Code)
	}

	// 2. GET /defaults
	wDef := sendPromptReq(r, http.MethodGet, "/api/admin/system/prompts/defaults", nil, "admin-token")
	if wDef.Code != http.StatusOK {
		t.Fatalf("GET defaults status=%d body=%s", wDef.Code, wDef.Body.String())
	}
	var defBody struct {
		Code string `json:"code"`
		Data []struct {
			Type           string `json:"type"`
			MatchesDefault bool   `json:"matchesDefault"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wDef.Body.Bytes(), &defBody)
	if defBody.Code != errcode.CodeSuccess || len(defBody.Data) != 12 {
		t.Fatalf("unexpected defaults body: %s", wDef.Body.String())
	}

	// 3. POST 创建草稿 -> POST activate -> POST disable -> DELETE -> POST reset-default
	wCreate := sendPromptReq(r, http.MethodPost, "/api/admin/system/prompts", map[string]any{
		"type":    "TEXT_REPLY",
		"name":    "测试回复版",
		"content": "你是测试智能助手。",
	}, "admin-token")
	if wCreate.Code != http.StatusOK {
		t.Fatalf("POST create status=%d body=%s", wCreate.Code, wCreate.Body.String())
	}
	var verBody struct {
		Code string `json:"code"`
		Data struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			Enabled   bool   `json:"enabled"`
			CreatedAt string `json:"createdAt"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wCreate.Body.Bytes(), &verBody)
	if verBody.Data.ID == "" || verBody.Data.Enabled || strings.Contains(verBody.Data.CreatedAt, "Z") {
		t.Fatalf("unexpected create response: %s", wCreate.Body.String())
	}
	verID := verBody.Data.ID

	wAct := sendPromptReq(r, http.MethodPost, "/api/admin/system/prompts/"+verID+"/activate", nil, "admin-token")
	_ = json.Unmarshal(wAct.Body.Bytes(), &verBody)
	if wAct.Code != http.StatusOK || !verBody.Data.Enabled {
		t.Fatalf("activate failed: %s", wAct.Body.String())
	}

	wDis := sendPromptReq(r, http.MethodPost, "/api/admin/system/prompts/"+verID+"/disable", nil, "admin-token")
	_ = json.Unmarshal(wDis.Body.Bytes(), &verBody)
	if wDis.Code != http.StatusOK || verBody.Data.Enabled {
		t.Fatalf("disable failed: %s", wDis.Body.String())
	}

	wDel := sendPromptReq(r, http.MethodDelete, "/api/admin/system/prompts/"+verID, nil, "admin-token")
	if wDel.Code != http.StatusOK {
		t.Fatalf("delete failed: %s", wDel.Body.String())
	}

	wReset := sendPromptReq(r, http.MethodPost, "/api/admin/system/prompts/TEXT_REPLY/reset-default", nil, "admin-token")
	_ = json.Unmarshal(wReset.Body.Bytes(), &verBody)
	if wReset.Code != http.StatusOK || !verBody.Data.Enabled {
		t.Fatalf("reset-default failed: %s", wReset.Body.String())
	}

	wList := sendPromptReq(r, http.MethodGet, "/api/admin/system/prompts?type=TEXT_REPLY", nil, "admin-token")
	if wList.Code != http.StatusOK {
		t.Fatalf("list failed: %s", wList.Body.String())
	}
}

func sendPromptReq(r http.Handler, method, path string, payload any, token string) *httptest.ResponseRecorder {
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
