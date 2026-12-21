package ticket

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"gorm.io/gorm"
)

func TestStaffTransitionMatrix(t *testing.T) {
	allowed := map[Status]map[string]Status{
		StatusSubmitted:  {"ACCEPT": StatusProcessing, "UPDATE_PROGRESS": StatusProcessing, "COMPLETE": StatusCompleted, "CLOSE": StatusClosed},
		StatusProcessing: {"UPDATE_PROGRESS": StatusProcessing, "COMPLETE": StatusCompleted, "CLOSE": StatusClosed},
		StatusCompleted:  {"CLOSE": StatusClosed},
	}
	for _, from := range []Status{StatusSubmitted, StatusProcessing, StatusCompleted, StatusClosed, StatusCancelled, StatusUnknown} {
		for _, action := range []string{"ACCEPT", "UPDATE_PROGRESS", "COMPLETE", "CLOSE", "BAD_ACTION"} {
			next, err := nextStatus(from, AdminWorkOrderHandleRequest{Action: action, Progress: "进展", Result: "已处理"})
			want, ok := allowed[from][action]
			if (err == nil) != ok || next != want {
				t.Errorf("%s + %s = %s, err=%v", from, action, next, err)
			}
		}
	}
	for _, action := range []string{"UPDATE_PROGRESS", "COMPLETE"} {
		if _, err := nextStatus(StatusSubmitted, AdminWorkOrderHandleRequest{Action: action}); err == nil {
			t.Errorf("%s accepted empty input", action)
		}
	}
}

func newBug(t *testing.T, svc *Service, actor ActorContext) *SummaryItem {
	t.Helper()
	res, err := svc.CreateOrUpdate(t.Context(), actor, "bug.general", map[string]any{
		"ticket_title": "导出异常", "problem_description": "导出过程没有响应", "contact": "private@example.org",
	})
	if err != nil || !res.OK {
		t.Fatalf("create: %+v %v", res, err)
	}
	return res.WorkOrder
}

func TestVersionConflictAndAuditRollback(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, config.TicketConfig{}, nil)
	actor := ActorContext{CustomerID: "customer", GenerationID: "first"}
	order := newBug(t, svc, actor)
	var stale model.WorkOrder
	if err := env.DB.First(&stale, order.WorkOrderID).Error; err != nil {
		t.Fatal(err)
	}
	scene, _ := ParseScene(stale.SceneCode)
	replay, err := svc.activeDuplicate(env.DB, actor.CustomerID, scene, stale.IdempotencyKey, stale.BizDedupHash)
	if err != nil || replay == nil || !replay.OK || replay.WorkOrder.WorkOrderID != stale.ID {
		t.Fatal("same generation must win over business deduplication")
	}
	if stale.SourceMessageID != nil || stale.CancelReason != nil || stale.AssignedStaffID != nil {
		t.Fatal("missing values must be NULL")
	}
	if _, err := svc.HandleAdminOrder(t.Context(), stale.ID, "staff", AdminWorkOrderHandleRequest{Action: "ACCEPT"}); err != nil {
		t.Fatal(err)
	}
	err = env.DB.Transaction(func(tx *gorm.DB) error {
		return changeOrder(tx, &stale, map[string]any{"progress": "stale"}, model.WorkOrderEvent{EventType: "UPDATED", CreatedAt: time.Now()})
	})
	if !errors.Is(err, errVersionConflict) {
		t.Fatalf("stale snapshot returned %v", err)
	}
	// 让事件写入失败，检查工单主表不能单独提交。
	auditErr := errors.New("audit unavailable")
	err = env.DB.Callback().Create().Before("gorm:create").Register("test:fail_event", func(tx *gorm.DB) {
		if tx.Statement.Table == "work_order_event" {
			tx.AddError(auditErr)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := svc.Cancel(t.Context(), actor, "", stale.ID, "", ""); !errors.Is(err, auditErr) || res != nil {
		t.Fatalf("cancel did not roll back: %+v %v", res, err)
	}
	if res, err := svc.CreateOrUpdate(t.Context(), ActorContext{CustomerID: "other", GenerationID: "other"}, "bug.general", map[string]any{
		"ticket_title": "出现异常", "problem_description": "页面白屏",
	}); !errors.Is(err, auditErr) || res != nil {
		t.Fatalf("create did not roll back: %+v %v", res, err)
	}
	var rows []model.WorkOrder
	if err := env.DB.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Version != 1 || rows[0].Status != "PROCESSING" || rows[0].Progress == "stale" || rows[0].FinishedAt != nil {
		t.Fatalf("unexpected state after rollback: %v", err)
	}
	detail, err := svc.GetAdminOrderDetail(t.Context(), stale.ID, "staff")
	if err != nil || len(detail.Events) != 2 || detail.Events[0].SourceMessageID != nil || parseJSONMap(detail.Events[0].DiffJSON)["contact"] != "[masked]" {
		t.Fatal("unexpected timeline")
	}
}

func TestConcurrentCreateUpdateAndCancel(t *testing.T) {
	env := testutil.NewEnv(t)
	// SQLite 不支持 FOR UPDATE。串行化 SQLite 的写事务，旧版本拒绝由独立快照测试验证。
	pool, err := env.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	svc := NewService(env.DB, config.TicketConfig{}, nil)
	actor := ActorContext{CustomerID: "customer", GenerationID: "gen"}
	ctx := t.Context()
	const n = 8
	run := func(do func(int) error) {
		t.Helper()
		var wg sync.WaitGroup
		start := make(chan struct{})
		for j := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := do(j); err != nil {
					t.Error(err)
				}
			}()
		}
		close(start)
		wg.Wait()
	}
	var ids [n]int64
	run(func(j int) error {
		res, err := svc.CreateOrUpdate(ctx, actor, "BUG_GENERAL", map[string]any{"ticket_title": "卡顿", "problem_description": "应用加载缓慢"})
		if err != nil || res == nil || !res.OK || res.Status != "CREATED" {
			return fmt.Errorf("create #%d: %+v %v", j, res, err)
		}
		ids[j] = res.WorkOrder.WorkOrderID
		return nil
	})
	id := ids[0]
	for _, v := range ids {
		if v != id || id == 0 {
			t.Fatal("idempotent create returned different orders")
		}
	}
	run(func(j int) error {
		input := map[string]any{"work_order_id": id, "reproduction_steps": fmt.Sprintf("步骤 %d", j)}
		res, err := svc.CreateOrUpdate(ctx, actor, "bug.general", input)
		if err != nil || !res.OK || res.Status != "UPDATED" {
			return fmt.Errorf("update #%d: %+v %v", j, res, err)
		}
		return nil
	})
	var row model.WorkOrder
	if err := env.DB.First(&row, id).Error; err != nil || row.Version != n || row.UnreadCustomerUpdates != n {
		t.Fatalf("version=%d unread=%d err=%v", row.Version, row.UnreadCustomerUpdates, err)
	}
	run(func(j int) error {
		res, err := svc.Cancel(ctx, actor, "", 0, row.TicketNo, "")
		if err != nil || !res.OK || res.Status != "CANCELLED" {
			return fmt.Errorf("cancel #%d: %+v %v", j, res, err)
		}
		return nil
	})
	if err := env.DB.First(&row, id).Error; err != nil || row.Version != n+1 || row.Status != "CANCELLED" {
		t.Fatal("cancellation was not idempotent")
	}
	detail, err := svc.GetAdminOrderDetail(ctx, id, "staff")
	if err != nil || len(detail.Events) != n+2 || detail.Events[n+1].EventType != "CANCELLED" || detail.UnreadCustomerUpdates != 0 {
		t.Fatal("lost or duplicated events")
	}
}
