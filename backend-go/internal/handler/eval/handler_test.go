package eval_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	evalhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/eval"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	evalsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/eval"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

type stubEvalAuth struct{}

func (stubEvalAuth) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	if token == "admin" {
		return &port.AdminIdentity{UserID: "admin_1", Access: "admin"}, nil
	}
	if token == "staff" {
		return &port.AdminIdentity{UserID: "staff_1", Access: "staff"}, nil
	}
	return nil, nil
}

func (stubEvalAuth) VerifyCustomerAccessToken(_ context.Context, _ string) (*port.CustomerIdentity, error) {
	return nil, nil
}

type stubEvalAI struct{}

func (stubEvalAI) Health(context.Context) (*aiv1.HealthResponse, error) {
	return &aiv1.HealthResponse{Ok: true, JudgeModel: "qwen-max", JudgeFingerprint: "fp-http"}, nil
}
func (stubEvalAI) StreamAgentReply(context.Context, *aiv1.AgentReplyRequest, func(*aiv1.AgentReplyEvent) error) error {
	return nil
}
func (stubEvalAI) ListKnowledgeDocuments(context.Context, *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	return &aiv1.ListKnowledgeDocumentsResponse{}, nil
}
func (stubEvalAI) GetKnowledgeDocument(context.Context, string) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{}, nil
}
func (stubEvalAI) SaveKnowledgeDocument(context.Context, *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{}, nil
}
func (stubEvalAI) TriggerKnowledgeRefresh(context.Context, string, bool) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{}, nil
}
func (stubEvalAI) GetKnowledgeRefreshStatus(context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{}, nil
}
func (stubEvalAI) SearchKnowledge(context.Context, *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	return &aiv1.SearchKnowledgeResponse{}, nil
}
func (stubEvalAI) ScoreRagBatch(context.Context, *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	return &aiv1.ScoreRagBatchResponse{JudgeFingerprint: "fp-http"}, nil
}

func TestAdminEvalHandlerRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	svc := evalsvc.NewService(env.DB, env.RDB, config.EvalConfig{Enabled: true, TraceEnabled: true}, nil, stubEvalAI{}, nil)
	defer svc.Close()

	r := gin.New()
	evalhandler.NewHandler(svc).RegisterRoutes(r, stubEvalAuth{})

	// 1. 非管理员返回 403
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/eval/health", nil)
	req.Header.Set("Authorization", "Bearer staff")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for staff, got %d", w.Code)
	}

	// 2. GET /health & /overview
	for _, p := range []string{"/api/admin/eval/health", "/api/admin/eval/overview", "/api/admin/eval/datasets", "/api/admin/eval/runs", "/api/admin/eval/traces"} {
		w = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer admin")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"0000"`)) {
			t.Fatalf("GET %s failed: %d %s", p, w.Code, w.Body.String())
		}
	}

	// 3. POST /datasets & POST /datasets/:id/cases
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/admin/eval/datasets", bytes.NewBufferString(`{"name":"HTTP测试集","description":"desc"}`))
	req.Header.Set("Authorization", "Bearer admin")
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	var dsResp struct {
		Code string                  `json:"code"`
		Data evalsvc.DatasetResponse `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &dsResp)
	if dsResp.Code != "0000" || dsResp.Data.DatasetID == "" {
		t.Fatalf("POST /datasets failed: %s", w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/admin/eval/datasets/"+dsResp.Data.DatasetID+"/cases",
		bytes.NewBufferString(`{"question":"飞书云空间容量上限是多少","expectedChannel":"RAG","expectedBehavior":"ANSWER"}`))
	req.Header.Set("Authorization", "Bearer admin")
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"0000"`)) {
		t.Fatalf("POST /cases failed: %s", w.Body.String())
	}
}
