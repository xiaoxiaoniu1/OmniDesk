package agentgov_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/agentgov"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestAgentGovOrphanWorkOrderAutoCompensationAndReconcile(t *testing.T) {
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	ticketSvc := ticket.NewService(env.DB, config.TicketConfig{Enabled: true, DedupWindowMinutes: -1}, kodo.NewSigner(config.KodoConfig{}))
	govSvc := agentgov.NewService(
		env.DB,
		ticketSvc,
		agentgov.WithCompensationGrace(0), // 测试中零宽限期立即触发补偿扫描
		agentgov.WithReconcileBackoff(0),
	)

	ctx := context.Background()

	// 场景 A：Agent 任务执行过程中成功创建了 Bug 工单，随后流中断/模型失败（user_visible == 0），应自动补偿撤回该孤儿工单！
	task1, err := govSvc.StartTask(ctx, agentgov.StartTaskInput{
		TaskID:          "task_orphan_bug",
		ConversationID:  "conv_1",
		SessionID:       "sess_1",
		CustomerID:      "cust_1",
		GenerationID:    "gen_orphan_1",
		SourceMessageID: "msg_orphan_1",
	})
	if err != nil || task1 != "task_orphan_bug" {
		t.Fatalf("StartTask failed: %v", err)
	}

	adm, err := govSvc.BeginOperation(ctx, agentgov.BeginOperationInput{
		OperationID:     "task_orphan_bug:1:call_1",
		TaskID:          task1,
		ConversationID:  "conv_1",
		SessionID:       "sess_1",
		CustomerID:      "cust_1",
		GenerationID:    "gen_orphan_1",
		SourceMessageID: "msg_orphan_1",
		StepNo:          1,
		ToolName:        agentgov.ToolWorkOrderCreate,
		OperationKind:   agentgov.KindWorkOrderCreate,
		SideEffectLevel: agentgov.SideEffectReversible,
		BusinessKey:     "gen_orphan_1:bug.general",
	})
	if err != nil || adm.Decision != agentgov.DecisionExecute {
		t.Fatalf("BeginOperation unexpected: %+v err=%v", adm, err)
	}

	woRes, err := ticketSvc.CreateOrUpdate(ctx, ticket.ActorContext{
		CustomerID:      "cust_1",
		ConversationID:  "conv_1",
		SessionID:       "sess_1",
		GenerationID:    "gen_orphan_1",
		SourceMessageID: "msg_orphan_1",
	}, "bug.general", map[string]any{
		"ticket_title":        "孤儿 Bug 工单测试",
		"problem_description": "本轮模型流失败后应自动回滚取消该工单",
	})
	if err != nil || !woRes.OK {
		t.Fatalf("create orphan bug order failed: %+v err=%v", woRes, err)
	}
	orphanOrderID := woRes.WorkOrder.WorkOrderID

	// 模拟写入结果未决（UNKNOWN），先通过 ReconcileDueOperations 自动对账识别工单已落库
	if err := govSvc.MarkOperationUnknown(ctx, adm.OperationID, "RPC_TIMEOUT", ""); err != nil {
		t.Fatalf("MarkOperationUnknown: %v", err)
	}
	reconciled, err := govSvc.ReconcileDueOperations(ctx)
	if err != nil || reconciled != 1 {
		t.Fatalf("ReconcileDueOperations expected 1, got %d err=%v", reconciled, err)
	}
	opAfterRec, _ := govSvc.GetOperation(ctx, adm.OperationID)
	if opAfterRec == nil || opAfterRec.Status != agentgov.OpSuccess || opAfterRec.ExternalRef != strconv.FormatInt(orphanOrderID, 10) {
		t.Fatalf("expected operation reconciled to SUCCESS with externalRef, got: %+v", opAfterRec)
	}

	// 任务失败且 user_visible == 0 -> 执行 CompensateDueTasks 自动回滚取消孤儿 Bug 工单
	if err := govSvc.FinishTask(ctx, task1, agentgov.TaskFailed); err != nil {
		t.Fatalf("FinishTask: %v", err)
	}
	compensated, err := govSvc.CompensateDueTasks(ctx)
	if err != nil || compensated != 1 {
		t.Fatalf("CompensateDueTasks expected 1 compensated, got %d err=%v", compensated, err)
	}

	var dbOrder model.WorkOrder
	if err := env.DB.Where("id = ?", orphanOrderID).First(&dbOrder).Error; err != nil {
		t.Fatalf("load compensated work order: %v", err)
	}
	if dbOrder.Status != string(ticket.StatusCancelled) || dbOrder.CancelReason == nil || *dbOrder.CancelReason != ticket.CancelReasonAgentRollback {
		t.Fatalf("expected work order CANCELLED with agent_rollback, got status=%s reason=%v", dbOrder.Status, dbOrder.CancelReason)
	}

	detail, err := govSvc.GetTaskDetail(ctx, task1)
	if err != nil || len(detail.Operations) != 1 || detail.Operations[0].CompensationStatus != agentgov.CompCompensated {
		t.Fatalf("GetTaskDetail expected COMPENSATED, got: %+v err=%v", detail, err)
	}

	// 场景 B：若任务已对用户可见（MarkUserVisible），即使后续状态异常也严禁自动撤回用户已见工单！
	task2, _ := govSvc.StartTask(ctx, agentgov.StartTaskInput{
		TaskID: "task_visible_bug", SessionID: "sess_1", CustomerID: "cust_1", GenerationID: "gen_vis_2",
	})
	adm2, _ := govSvc.BeginOperation(ctx, agentgov.BeginOperationInput{
		OperationID:     "task_visible_bug:1:call_1",
		TaskID:          task2,
		CustomerID:      "cust_1",
		GenerationID:    "gen_vis_2",
		StepNo:          1,
		ToolName:        agentgov.ToolWorkOrderCreate,
		OperationKind:   agentgov.KindWorkOrderCreate,
		SideEffectLevel: agentgov.SideEffectReversible,
		BusinessKey:     "gen_vis_2:bug.general",
	})
	visOrder, _ := ticketSvc.CreateOrUpdate(ctx, ticket.ActorContext{
		CustomerID: "cust_1", GenerationID: "gen_vis_2",
	}, "bug.general", map[string]any{
		"ticket_title":        "已对用户展示的 Bug 工单",
		"problem_description": "用户已看到单号，严禁自动回滚",
	})
	_ = govSvc.MarkOperationSuccess(ctx, adm2.OperationID, "{}", "CREATED", strconv.FormatInt(visOrder.WorkOrder.WorkOrderID, 10))
	_ = govSvc.MarkUserVisible(ctx, task2)
	_ = govSvc.FinishTask(ctx, task2, agentgov.TaskFailed)

	comp2, err := govSvc.CompensateDueTasks(ctx)
	if err != nil || comp2 != 0 {
		t.Fatalf("user_visible task must NOT be compensated, got comp=%d err=%v", comp2, err)
	}
	var visDB model.WorkOrder
	_ = env.DB.Where("id = ?", visOrder.WorkOrder.WorkOrderID).First(&visDB).Error
	if visDB.Status != string(ticket.StatusSubmitted) {
		t.Fatalf("visible work order must remain SUBMITTED, got %s", visDB.Status)
	}

	// 验证内置定时脚本可执行
	for _, h := range govSvc.ScheduleHandlers() {
		if _, err := h.Execute(ctx); err != nil {
			t.Fatalf("schedule handler %s failed: %v", h.ScriptCode(), err)
		}
	}
	_ = time.Now()
}
