package ticket_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	tickethandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	ticketsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

type stubStaffVerifier struct{}

func (stubStaffVerifier) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	if token == "staff-token" {
		return &port.AdminIdentity{UserID: "staff_99", Access: "staff"}, nil
	}
	return nil, nil
}

func (stubStaffVerifier) VerifyCustomerAccessToken(_ context.Context, _ string) (*port.CustomerIdentity, error) {
	return nil, nil
}

func TestAdminTicketHandlerRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	svc := ticketsvc.NewService(env.DB, config.TicketConfig{Enabled: true}, kodo.NewSigner(config.KodoConfig{}))

	created, err := svc.CreateOrUpdate(context.Background(), ticketsvc.ActorContext{
		CustomerID: "cust_1", ConversationID: "conv_1", GenerationID: "gen_http_1",
	}, "bug.general", map[string]any{
		"ticket_title":        "管理端 HTTP 接口测试工单",
		"problem_description": "测试列表、详情与处理动作路由",
	})
	if err != nil || !created.OK {
		t.Fatalf("seed work order: %v", err)
	}
	woID := created.WorkOrder.WorkOrderID

	r := gin.New()
	tickethandler.NewHandler(svc).RegisterRoutes(r, stubStaffVerifier{})

	// 1. GET /api/admin/tickets
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/tickets?domain=BUG", nil)
	req.Header.Set("Authorization", "Bearer staff-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"total":1`)) {
		t.Fatalf("GET /api/admin/tickets unexpected: code=%d body=%s", w.Code, w.Body.String())
	}

	// 2. POST /api/admin/tickets/:id/handle
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/admin/tickets/%d/handle", woID),
		bytes.NewBufferString(`{"action":"ACCEPT","note":"坐席接单"}`))
	req.Header.Set("Authorization", "Bearer staff-token")
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST handle status=%d body=%s", w.Code, w.Body.String())
	}
	var detailResp struct {
		Code string                                 `json:"code"`
		Data ticketsvc.AdminWorkOrderDetailResponse `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &detailResp)
	if detailResp.Code != "0000" || detailResp.Data.Status != "PROCESSING" {
		t.Fatalf("expected PROCESSING after ACCEPT, got: %+v", detailResp)
	}

	// 3. GET /api/admin/tickets/:id
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/admin/tickets/%d", woID), nil)
	req.Header.Set("Authorization", "Bearer staff-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"PROCESSING"`)) {
		t.Fatalf("GET detail unexpected: %s", w.Body.String())
	}
}
