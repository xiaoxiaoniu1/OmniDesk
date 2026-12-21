package grpcserver_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	"google.golang.org/protobuf/proto"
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
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// 重复创建只落一张工单，返回完整回放结果。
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
	if err != nil || !proto.Equal(r1, r2) {
		t.Fatalf("replayed CreateWorkOrder mismatch: r1=%+v r2=%+v err=%v", r1, r2, err)
	}

	op, err := govSvc.GetOperation(ctx, createReq.GetCtx().GetOperationId())
	if err != nil || op == nil || op.OperationKind != agentgov.KindWorkOrderCreate || op.SideEffectLevel != agentgov.SideEffectReversible || op.BusinessKey != "gen_g1:bug.general" || op.ExternalRef == "" {
		t.Fatalf("unexpected create operation: %v", err)
	}
	var woCount int64
	if err := env.DB.Model(&model.WorkOrder{}).Count(&woCount).Error; err != nil {
		t.Fatal(err)
	}
	if woCount != 1 {
		t.Fatalf("expected exactly 1 work_order row after duplicate gRPC retry, got %d", woCount)
	}

	// 查单仅读取当前客户的工单。
	qResp, err := client.QueryWorkOrders(ctx, &toolv1.QueryWorkOrdersToolRequest{
		CustomerId: "cust_g1",
		Domain:     "BUG",
		Limit:      5,
	})
	if err != nil || !qResp.GetOk() || len(qResp.GetItems()) != 1 {
		t.Fatalf("QueryWorkOrders unexpected: %+v err=%v", qResp, err)
	}

	// 重试撤单仍返回首次的取消结果。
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
	if err != nil || !proto.Equal(c1, c2) {
		t.Fatalf("replayed CancelWorkOrder failed: %+v err=%v", c2, err)
	}

	// 重试转人工只调用一次下游。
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
	if err != nil || !proto.Equal(h1, h2) {
		t.Fatalf("replayed RequestHumanHandoff failed: %+v err=%v", h2, err)
	}
	if handoff.calls.Load() != 1 {
		t.Fatalf("expected underlying handoffPort called once, got %d", handoff.calls.Load())
	}
}

func TestInvalidPayloadAndFailureReplay(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := ticket.NewService(env.DB, config.TicketConfig{Enabled: true}, nil)
	gov := agentgov.NewService(env.DB, svc)
	server := grpcserver.NewToolServer(svc, gov, nil)
	ctx := t.Context()
	req := &toolv1.CreateWorkOrderToolRequest{
		Ctx:       &toolv1.ToolOperationContext{OperationId: "create-invalid", CustomerId: "customer"},
		SceneCode: "bug.general",
	}
	for _, raw := range []string{"null", "[]", "{", "{} {}", "{} trailing"} {
		req.PayloadJson = raw
		resp, err := server.CreateWorkOrder(ctx, req)
		if err != nil || resp.GetErrorCode() != "INVALID_PAYLOAD_JSON" {
			t.Fatalf("payload %q: code=%s err=%v", raw, resp.GetErrorCode(), err)
		}
	}
	var rows int64
	if err := env.DB.Model(&model.AgentOperation{}).Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("unexpected WAL rows: %d err=%v", rows, err)
	}

	req.PayloadJson = "{}"
	failed, err := server.CreateWorkOrder(ctx, req)
	if err != nil || failed.GetOk() || failed.GetStatus() != "VALIDATION_ERROR" {
		t.Fatalf("validation response: %v err=%v", failed, err)
	}
	req.TitleSummary = "标题"
	req.ModuleName = "会议"
	req.PayloadJson = `{"problem_description":"画面未显示"}`
	replay, err := server.CreateWorkOrder(ctx, req)
	if err != nil || !proto.Equal(failed, replay) {
		t.Fatalf("failed operation not replayed: %v", err)
	}
	req.Ctx.OperationId = "create-valid"
	created, err := server.CreateWorkOrder(ctx, req)
	if err != nil || !created.GetOk() || created.GetWorkOrder().GetTitleSummary() != "[会议] 标题" {
		t.Fatalf("bug fields: %v err=%v", created, err)
	}
}

type handoffFunc func(context.Context) (string, error)

func (f handoffFunc) TransferToHuman(ctx context.Context, _, _, _ string) (string, error) {
	return f(ctx)
}

func TestHandoffInFlightAndCancellation(t *testing.T) {
	env := testutil.NewEnv(t)
	gov := agentgov.NewService(env.DB, nil)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	entered := make(chan struct{})
	finish := make(chan struct{})
	var calls atomic.Int32
	handoff := handoffFunc(func(c context.Context) (string, error) {
		if calls.Add(1) != 1 {
			return "", errors.New("duplicate execution")
		}
		close(entered)
		select {
		case <-finish:
			// 下游已经提交，此时客户端断开也必须能回放成功结果。
			cancel()
			return "QUEUEING", nil
		case <-c.Done():
			return "", c.Err()
		}
	})
	srv := grpcserver.NewToolServer(nil, gov, handoff)
	req := &toolv1.HumanHandoffToolRequest{Ctx: &toolv1.ToolOperationContext{OperationId: "handoff-one", ConversationId: "conv"}}
	done := make(chan error, 1)
	go func() {
		_, err := srv.RequestHumanHandoff(call, req)
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("unexpected early return: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	pending, err := srv.RequestHumanHandoff(ctx, req)
	close(finish)
	if firstErr := <-done; firstErr != nil {
		t.Fatal(firstErr)
	}
	if err != nil || pending.GetOk() || !strings.Contains(pending.GetObservation(), "PENDING_RECONCILE") {
		t.Fatalf("concurrent request: %v err=%v", pending, err)
	}
	replay, err := srv.RequestHumanHandoff(ctx, req)
	if err != nil || !replay.GetOk() || replay.GetMode() != "QUEUEING" || calls.Load() != 1 {
		t.Fatalf("replay: %v calls=%d err=%v", replay, calls.Load(), err)
	}
}

func TestUpdateKeepsIntegerIDAndUnknownExecutionIsBlocked(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := ticket.NewService(env.DB, config.TicketConfig{Enabled: true}, nil)
	gov := agentgov.NewService(env.DB, svc)
	server := grpcserver.NewToolServer(svc, gov, nil)
	ctx := t.Context()
	req := &toolv1.CreateWorkOrderToolRequest{
		Ctx:       &toolv1.ToolOperationContext{OperationId: "update-large", CustomerId: "customer"},
		SceneCode: "bug.general", PayloadJson: `{"work_order_id":9007199254740993,"problem_description":"无法共享"}`,
	}
	if _, err := server.CreateWorkOrder(ctx, req); err != nil {
		t.Fatal(err)
	}
	op, err := gov.GetOperation(ctx, req.GetCtx().GetOperationId())
	if err != nil || op == nil || op.BusinessKey != "wo:9007199254740993" || op.OperationKind != agentgov.KindWorkOrderUpdate || op.SideEffectLevel != agentgov.SideEffectIrreversible {
		t.Fatalf("invalid update metadata: %v", err)
	}

	// 仅移除本测试的内存工单表以模拟数据库执行失败。
	if err := env.DB.Migrator().DropTable(&model.WorkOrder{}); err != nil {
		t.Fatal(err)
	}
	cancel := &toolv1.CancelWorkOrderToolRequest{Ctx: &toolv1.ToolOperationContext{OperationId: "cancel-db-error", CustomerId: "customer"}, WorkOrderId: 1}
	if _, err := server.CancelWorkOrder(ctx, cancel); err == nil {
		t.Fatal("expected execution error")
	}
	op, err = gov.GetOperation(ctx, cancel.GetCtx().GetOperationId())
	if err != nil || op == nil || op.Status != agentgov.OpUnknown || op.ErrorCode != "DB_EXECUTION_ERROR" {
		t.Fatalf("missing unknown operation: %v", err)
	}
	blocked, err := server.CancelWorkOrder(ctx, cancel)
	if err != nil || blocked.GetStatus() != "PENDING_RECONCILE" || blocked.GetErrorCode() != "OPERATION_PENDING_RECONCILE" {
		t.Fatalf("unexpected reconcile result: %v %v", blocked, err)
	}
}

func TestHandoffFailureAndInterruptedOperation(t *testing.T) {
	env := testutil.NewEnv(t)
	gov := agentgov.NewService(env.DB, nil)
	for _, tc := range []struct {
		id        string
		interrupt bool
		status    string
	}{
		{"rejected", false, agentgov.OpFailed},
		{"interrupted", true, agentgov.OpUnknown},
	} {
		t.Run(tc.id, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			srv := grpcserver.NewToolServer(nil, gov, handoffFunc(func(ctx context.Context) (string, error) {
				calls++
				if tc.interrupt {
					cancel()
					return "", ctx.Err()
				}
				return "", errors.New("handoff refused")
			}))
			req := &toolv1.HumanHandoffToolRequest{Ctx: &toolv1.ToolOperationContext{OperationId: tc.id, ConversationId: "conv"}}
			first, err := srv.RequestHumanHandoff(ctx, req)
			if err != nil || first.GetOk() {
				t.Fatalf("failure response: %v", err)
			}
			op, err := gov.GetOperation(t.Context(), tc.id)
			if err != nil || op == nil || op.Status != tc.status {
				t.Fatalf("expected %s: %v", tc.status, err)
			}
			again, err := srv.RequestHumanHandoff(t.Context(), req)
			if err != nil || calls != 1 {
				t.Fatalf("re-executed handoff: calls=%d err=%v", calls, err)
			}
			if tc.interrupt {
				if !strings.Contains(again.GetObservation(), "PENDING_RECONCILE") {
					t.Fatal("interrupted handoff should wait for reconciliation")
				}
			} else if !proto.Equal(first, again) {
				t.Fatal("rejection was not replayed")
			}
		})
	}
}
