package agent_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	agenthandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/agent"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/agentgov"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

type stubAgentAuth struct{}

func (stubAgentAuth) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	if token == "ok" {
		return &port.AdminIdentity{UserID: "staff_1", Access: "admin"}, nil
	}
	return nil, nil
}

func (stubAgentAuth) VerifyCustomerAccessToken(_ context.Context, _ string) (*port.CustomerIdentity, error) {
	return nil, nil
}

func TestAdminAgentTaskHandlerRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	tSvc := ticket.NewService(env.DB, config.TicketConfig{}, kodo.NewSigner(config.KodoConfig{}))
	gov := agentgov.NewService(env.DB, tSvc)

	ctx := context.Background()
	_, _ = gov.StartTask(ctx, agentgov.StartTaskInput{
		TaskID: "task_h1", ConversationID: "conv_1", SessionID: "sess_h1", CustomerID: "cust_1",
	})
	_, _ = gov.BeginOperation(ctx, agentgov.BeginOperationInput{
		OperationID: "task_h1:1:c1", TaskID: "task_h1", SessionID: "sess_h1",
		CustomerID: "cust_1", StepNo: 1, ArgumentsSummary: "private-arguments", ToolName: "cs_work_order_create",
		OperationKind: "WORK_ORDER_CREATE", SideEffectLevel: "REVERSIBLE",
	})

	if err := gov.MarkOperationSuccess(ctx, "task_h1:1:c1", "private-observation", "CREATED", "1"); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	agenthandler.NewHandler(gov).RegisterRoutes(r, stubAgentAuth{})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/agent/tasks?sessionId=sess_h1", nil)
	req.Header.Set("Authorization", "Bearer ok")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"task_h1"`)) || !bytes.Contains(w.Body.Bytes(), []byte(`"operations":[]`)) {
		t.Fatalf("GET /api/admin/agent/tasks unexpected: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/admin/agent/tasks/task_h1", nil)
	req.Header.Set("Authorization", "Bearer ok")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"cs_work_order_create"`)) || bytes.Contains(w.Body.Bytes(), []byte("private-")) {
		t.Fatalf("GET /api/admin/agent/tasks/task_h1 unexpected: %d %s", w.Code, w.Body.String())
	}
}
