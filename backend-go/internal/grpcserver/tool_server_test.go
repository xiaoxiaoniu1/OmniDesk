package grpcserver_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	toolv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/tool/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/grpcserver"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/agentgov"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type stubHandoffPort struct {
	calls atomic.Int32
}

func (h *stubHandoffPort) TransferToHuman(_ context.Context, _, _, _ string) (string, error) {
	h.calls.Add(1)
	return "QUEUEING", nil
}

func TestBusinessToolServiceGRPCIdempotency(t *testing.T) {
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	ticketSvc := ticket.NewService(env.DB, config.TicketConfig{Enabled: true}, kodo.NewSigner(config.KodoConfig{}))
	govSvc := agentgov.NewService(env.DB, ticketSvc)
	handoff := &stubHandoffPort{}

	toolSrv := grpcserver.NewToolServer(ticketSvc, govSvc, handoff)
	lis := bufconn.Listen(1024 * 1024)
	gSrv := grpcserver.NewGRPCServer(toolSrv)
	go func() { _ = gSrv.Serve(lis) }()
	t.Cleanup(func() {
		gSrv.Stop()
		_ = lis.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial bufconn: %v", err)
	}
	defer conn.Close()

	client := toolv1.NewBusinessToolServiceClient(conn)
	ctx := context.Background()

	// 1. CreateWorkOrder 相同 operation_id 重试两次：只创建 1 张工单且幂等重放相同单号
	createReq := &toolv1.CreateWorkOrderToolRequest{
		Ctx: &toolv1.ToolOperationContext{
			OperationId:     "task_g1:1:tc_create_1",
			AgentTaskId:     "task_g1",
			ConversationId:  "conv_g1",
			SessionId:       "sess_g1",
			CustomerId:      "cust_g1",
			GenerationId:    "gen_g1",
			SourceMessageId: "msg_g1",
			StepNo:          1,
			ToolName:        "cs_work_order_create",
		},
		SceneCode:   "bug.general",
		PayloadJson: `{"ticket_title":"视频会议屏幕共享黑屏","problem_description":"外接显示器共享全屏时对方看到黑屏","module_name":"飞书会议"}`,
	}

	r1, err := client.CreateWorkOrder(ctx, createReq)
	if err != nil || !r1.GetOk() || r1.GetStatus() != "CREATED" || r1.GetWorkOrder() == nil {
		t.Fatalf("first CreateWorkOrder failed: resp=%+v err=%v", r1, err)
	}
	r2, err := client.CreateWorkOrder(ctx, createReq)
	if err != nil || !r2.GetOk() || r2.GetWorkOrder().GetWorkOrderId() != r1.GetWorkOrder().GetWorkOrderId() {
		t.Fatalf("replayed CreateWorkOrder mismatch: r1=%+v r2=%+v err=%v", r1, r2, err)
	}

	var woCount int64
	env.DB.Model(&model.WorkOrder{}).Count(&woCount)
	if woCount != 1 {
		t.Fatalf("expected exactly 1 work_order row after duplicate gRPC retry, got %d", woCount)
	}

	// 2. QueryWorkOrders 只读查询
	qResp, err := client.QueryWorkOrders(ctx, &toolv1.QueryWorkOrdersToolRequest{
		CustomerId: "cust_g1",
		Domain:     "BUG",
		Limit:      5,
	})
	if err != nil || !qResp.GetOk() || len(qResp.GetItems()) != 1 {
		t.Fatalf("QueryWorkOrders unexpected: %+v err=%v", qResp, err)
	}

	// 3. CancelWorkOrder 幂等重放
	cancelReq := &toolv1.CancelWorkOrderToolRequest{
		Ctx: &toolv1.ToolOperationContext{
			OperationId:    "task_g1:2:tc_cancel_1",
			AgentTaskId:    "task_g1",
			ConversationId: "conv_g1",
			CustomerId:     "cust_g1",
			StepNo:         2,
		},
		WorkOrderId: r1.GetWorkOrder().GetWorkOrderId(),
		Reason:      "user_cancelled",
	}
	c1, err := client.CancelWorkOrder(ctx, cancelReq)
	if err != nil || !c1.GetOk() || c1.GetStatus() != "CANCELLED" {
		t.Fatalf("CancelWorkOrder failed: %+v err=%v", c1, err)
	}
	c2, err := client.CancelWorkOrder(ctx, cancelReq)
	if err != nil || !c2.GetOk() || c2.GetStatus() != "CANCELLED" {
		t.Fatalf("replayed CancelWorkOrder failed: %+v err=%v", c2, err)
	}

	// 4. RequestHumanHandoff 相同 operation_id 重试两次：底层 IMHandoffPort 仅被调用 1 次！
	handoffReq := &toolv1.HumanHandoffToolRequest{
		Ctx: &toolv1.ToolOperationContext{
			OperationId:    "task_g1:3:tc_handoff_1",
			AgentTaskId:    "task_g1",
			ConversationId: "conv_g1",
			CustomerId:     "cust_g1",
			StepNo:         3,
		},
		Reason: "客户要求人工经理介入",
	}
	h1, err := client.RequestHumanHandoff(ctx, handoffReq)
	if err != nil || !h1.GetOk() || h1.GetMode() != "QUEUEING" {
		t.Fatalf("first RequestHumanHandoff failed: %+v err=%v", h1, err)
	}
	h2, err := client.RequestHumanHandoff(ctx, handoffReq)
	if err != nil || !h2.GetOk() || h2.GetMode() != "QUEUEING" {
		t.Fatalf("replayed RequestHumanHandoff failed: %+v err=%v", h2, err)
	}
	if handoff.calls.Load() != 1 {
		t.Fatalf("expected underlying handoffPort called once, got %d", handoff.calls.Load())
	}
}
