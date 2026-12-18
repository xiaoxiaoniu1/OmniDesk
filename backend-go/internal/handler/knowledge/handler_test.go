package knowledge_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	knowledgehandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/knowledge"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	knowledgesvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/knowledge"
)

type stubKnowledgeAuth struct{}

func (stubKnowledgeAuth) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	switch token {
	case "admin":
		return &port.AdminIdentity{UserID: "u_admin", Access: "admin"}, nil
	case "staff":
		return &port.AdminIdentity{UserID: "u_staff", Access: "staff"}, nil
	default:
		return nil, nil
	}
}

func (stubKnowledgeAuth) VerifyCustomerAccessToken(_ context.Context, _ string) (*port.CustomerIdentity, error) {
	return nil, nil
}

type noopAI struct{}

func (noopAI) Health(context.Context) (*aiv1.HealthResponse, error) {
	return &aiv1.HealthResponse{Ok: true}, nil
}
func (noopAI) StreamAgentReply(context.Context, *aiv1.AgentReplyRequest, func(*aiv1.AgentReplyEvent) error) error {
	return nil
}
func (noopAI) ListKnowledgeDocuments(context.Context, *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	return &aiv1.ListKnowledgeDocumentsResponse{
		Items: []*aiv1.KnowledgeDocumentSummary{{Key: "kb/doc.md", Size: 100, Etag: "e1"}},
	}, nil
}
func (noopAI) GetKnowledgeDocument(_ context.Context, key string) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{Key: key, Content: "hello"}, nil
}
func (noopAI) SaveKnowledgeDocument(_ context.Context, req *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{Key: req.GetKey(), Content: req.GetContent()}, nil
}
func (noopAI) TriggerKnowledgeRefresh(context.Context, string, bool) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{Status: "SUCCEEDED"}, nil
}
func (noopAI) GetKnowledgeRefreshStatus(context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{Status: "IDLE"}, nil
}
func (noopAI) SearchKnowledge(context.Context, *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	return &aiv1.SearchKnowledgeResponse{}, nil
}
func (noopAI) ScoreRagBatch(context.Context, *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	return &aiv1.ScoreRagBatchResponse{}, nil
}

func TestAdminKnowledgeHandlerRoutesAndRBAC(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	knowledgehandler.NewHandler(knowledgesvc.NewService(noopAI{})).RegisterRoutes(r, stubKnowledgeAuth{})

	// 普通 staff 访问返回 HTTP 403 + B0004
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/rag/documents", nil)
	req.Header.Set("Authorization", "Bearer staff")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || !bytes.Contains(w.Body.Bytes(), []byte(`"B0004"`)) {
		t.Fatalf("expected 403 B0004 for non-admin, got %d %s", w.Code, w.Body.String())
	}

	// admin 角色正常访问全部 6 个接口
	requests := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/admin/rag/documents?limit=20", ""},
		{http.MethodGet, "/api/admin/rag/document?key=kb/doc.md", ""},
		{http.MethodPut, "/api/admin/rag/document", `{"key":"kb/doc.md","etag":"e1","content":"updated md"}`},
		{http.MethodGet, "/api/admin/rag/refresh", ""},
		{http.MethodPost, "/api/admin/rag/refresh", ""},
		{http.MethodPost, "/api/admin/rag/document/refresh", `{"key":"kb/doc.md"}`},
	}
	for _, tc := range requests {
		w = httptest.NewRecorder()
		req = httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Authorization", "Bearer admin")
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"0000"`)) {
			t.Fatalf("%s %s failed: code=%d body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}
