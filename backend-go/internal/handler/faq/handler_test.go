package faq_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	faqhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/faq"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	faqsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/faq"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

type stubAuthVerifier struct{}

func (stubAuthVerifier) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	if token == "valid-admin-token" {
		return &port.AdminIdentity{UserID: "staff_1", Email: "a@b.com", Nickname: "Admin", Access: "admin"}, nil
	}
	return nil, nil
}

func (stubAuthVerifier) VerifyCustomerAccessToken(_ context.Context, _ string) (*port.CustomerIdentity, error) {
	return nil, nil
}

func TestAdminFAQHandlerRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	svc := faqsvc.NewService(env.DB, env.RDB, config.FAQConfig{Enabled: true, TopK: 5}, "")
	defer svc.Close()

	r := gin.New()
	faqhandler.NewHandler(svc).RegisterRoutes(r, stubAuthVerifier{})

	// 1. 未登录返回 401
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/faq/items", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthorized, got %d", w.Code)
	}

	// 2. 创建 FAQ
	createBody := `{"product":"飞书文档","module":"权限","question":"如何设置文档只读权限","answerShort":"在右上角分享设置中选择可阅读。"}`
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/admin/faq/items", bytes.NewBufferString(createBody))
	req.Header.Set("Authorization", "Bearer valid-admin-token")
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create FAQ status=%d body=%s", w.Code, w.Body.String())
	}
	var createResp struct {
		Code string              `json:"code"`
		Data faqsvc.ItemResponse `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &createResp)
	if createResp.Code != "0000" || createResp.Data.FAQID == "" {
		t.Fatalf("create FAQ response unexpected: %s", w.Body.String())
	}

	// 3. Multipart CSV 导入与重建索引
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "faqs.csv")
	_, _ = fw.Write([]byte("question,answer_short,product\n飞书如何建群,点击消息页加号选择创建群组,飞书消息\n"))
	_ = mw.Close()

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/admin/faq/import", &buf)
	req.Header.Set("Authorization", "Bearer valid-admin-token")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"imported":1`)) {
		t.Fatalf("CSV import unexpected: code=%d body=%s", w.Code, w.Body.String())
	}

	for _, path := range []string{
		"/api/admin/faq/items",
		"/api/admin/faq/products",
		"/api/admin/faq/items/" + createResp.Data.FAQID,
		"/api/admin/faq/query-logs",
		"/api/admin/faq/feedback",
	} {
		w = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer valid-admin-token")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"0000"`)) {
			t.Fatalf("GET %s failed: code=%d body=%s", path, w.Code, w.Body.String())
		}
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/admin/faq/index/rebuild", nil)
	req.Header.Set("Authorization", "Bearer valid-admin-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"docCount":2`)) {
		t.Fatalf("rebuild unexpected: %s", w.Body.String())
	}
}
