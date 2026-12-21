package agentgov

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestConcurrentWALAdmissionAndReplay(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, nil)
	ctx := context.Background()
	cmd := BeginOperationInput{OperationID: strings.Repeat("问题", 32), Retryable: true}
	id := NormalizeOperationID(cmd.OperationID)
	if len(id) > 128 || !utf8.ValidString(id) {
		t.Fatalf("invalid id %q", id)
	}
	race := func() {
		var wg sync.WaitGroup
		var admitted atomic.Int32
		for range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a, err := svc.BeginOperation(ctx, cmd)
				if err != nil {
					t.Error(err)
					return
				}
				if a.Decision == DecisionExecute {
					admitted.Add(1)
				} else if a.Decision != DecisionPendingReconcile {
					t.Errorf("decision %s", a.Decision)
				}
			}()
		}
		wg.Wait()
		if admitted.Load() != 1 {
			t.Fatalf("admitted %d", admitted.Load())
		}
	}
	race()
	if err := svc.MarkOperationFailed(ctx, id, "REJECT", ""); err != nil {
		t.Fatal(err)
	}
	race()
	if err := svc.MarkOperationSuccess(ctx, id, "cached", "CREATED", "12"); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkOperationUnknown(ctx, id, "late", ""); err != nil {
		t.Fatal(err)
	}
	a, err := svc.BeginOperation(ctx, cmd)
	if err != nil || a.Decision != DecisionReplay || a.Existing.ResultObservation != "cached" || a.Existing.Attempts != 1 {
		t.Fatalf("replay %+v %v", a, err)
	}
}

func TestReconcileStaleClaimCannotOverwriteNewOwner(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, nil, WithPendingStaleDuration(time.Minute), WithMaxAttempts(2), WithLeaseDuration(time.Second))
	ctx := context.Background()
	now := time.Now()
	op := model.AgentOperation{OperationID: "old", Status: OpPending, CreatedAt: now.Add(-time.Hour), NextRetryAt: now.Add(-time.Hour)}
	if err := env.DB.Create(&op).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BeginOperation(ctx, BeginOperationInput{OperationID: "fresh"}); err != nil {
		t.Fatal(err)
	}
	past := now.Add(-5 * time.Second)
	if ok, err := svc.claim(svc.dueReconciliation(env.DB, past), &op, past, "status", OpUnknown); err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	if n, err := svc.ReconcileDueOperations(ctx); err != nil || n != 1 {
		t.Fatalf("count=%d %v", n, err)
	}
	if err := svc.reconcileClaim(ctx, &op); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetOperation(ctx, "old")
	if err != nil || got.Status != OpManual || got.Attempts != 2 || got.LeaseUntil != nil {
		t.Fatalf("stale write %+v %v", got, err)
	}
}

func TestEnqueueRollbackLateSuccessAndExpiredLease(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, nil, WithCompensationGrace(0), WithReconcileBackoff(0), WithMaxAttempts(2))
	ctx := context.Background()
	id, err := svc.StartTask(ctx, StartTaskInput{TaskID: "failed"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"early", "late"} {
		_, err := svc.BeginOperation(ctx, BeginOperationInput{TaskID: id, OperationID: key, ToolName: ToolWorkOrderCreate, OperationKind: KindWorkOrderCreate, SideEffectLevel: SideEffectReversible})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.MarkOperationSuccess(ctx, "early", "cached", "CREATED", "11"); err != nil {
		t.Fatal(err)
	}
	if err := svc.FinishTask(ctx, id, TaskAbandoned); err != nil {
		t.Fatal(err)
	}
	if err := env.DB.Exec("CREATE TRIGGER reject_enqueue BEFORE UPDATE ON agent_operation BEGIN SELECT RAISE(ABORT,'test'); END").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CompensateDueTasks(ctx); err == nil {
		t.Fatal("lost enqueue error")
	}
	if err := env.DB.Exec("DROP TRIGGER reject_enqueue").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CompensateDueTasks(ctx); err != nil {
		t.Fatal(err)
	}
	early, err := svc.GetOperation(ctx, "early")
	if err != nil || early.CompensationStatus != CompFailed || early.Attempts != 1 {
		t.Fatalf("retry %+v %v", early, err)
	}
	expired := time.Now().Add(-time.Minute)
	if err := env.DB.Model(early).Updates(map[string]any{"compensation_status": CompCompensating, "lease_until": expired}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CompensateDueTasks(ctx); err != nil {
		t.Fatal(err)
	}
	early, err = svc.GetOperation(ctx, "early")
	if err != nil || early.CompensationStatus != CompManual || early.Attempts != 2 || early.LeaseUntil != nil {
		t.Fatalf("recovery %+v %v", early, err)
	}
	if err := svc.MarkOperationSuccess(ctx, "late", "", "CREATED", "12"); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkUserVisible(ctx, id); err != nil {
		t.Fatal(err)
	}
	late, err := svc.GetOperation(ctx, "late")
	if err != nil || late.CompensationStatus != CompManual || late.ErrorCode != "USER_VISIBLE" {
		t.Fatalf("late %+v %v", late, err)
	}
}

func TestRetentionKeepsTaskHeadersNeededForRecovery(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, nil, WithRetentionDays(1, 1))
	old := time.Now().Add(-48 * time.Hour)
	tasks := []model.AgentTask{
		{TaskID: "running", Status: TaskRunning, UpdatedAt: old},
		{TaskID: "pending", Status: TaskFailed, UpdatedAt: old},
		{TaskID: "compensating", Status: TaskFailed, UpdatedAt: old},
		{TaskID: "done", Status: TaskSucceeded, UpdatedAt: old},
	}
	ops := []model.AgentOperation{
		{OperationID: "unknown", TaskID: "pending", Status: OpUnknown, CompensationStatus: CompNone, UpdatedAt: old},
		{OperationID: "busy", TaskID: "compensating", Status: OpSuccess, CompensationStatus: CompCompensating, UpdatedAt: old},
		{OperationID: "cleared", TaskID: "done", Status: OpSuccess, CompensationStatus: CompNone, UpdatedAt: old},
	}
	if err := env.DB.Create(&tasks).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.DB.Create(&ops).Error; err != nil {
		t.Fatal(err)
	}
	if n, err := svc.CleanupExpired(context.Background()); err != nil || n != 2 {
		t.Fatalf("cleanup %d %v", n, err)
	}
	var ids []string
	if err := env.DB.Model(&model.AgentTask{}).Order("id").Pluck("task_id", &ids).Error; err != nil || strings.Join(ids, ",") != "running,pending,compensating" {
		t.Fatalf("remaining %v err=%v", ids, err)
	}
}

func TestConcurrentLateWALSuccessAfterScan(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := NewService(env.DB, nil, WithCompensationGrace(0))
	ctx := context.Background()
	id, err := svc.StartTask(ctx, StartTaskInput{TaskID: "late"})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.FinishTask(ctx, id, TaskAbandoned); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CompensateDueTasks(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, key := range []string{"a", "b", "c", "d", "e", "f"} {
		if _, err := svc.BeginOperation(ctx, BeginOperationInput{TaskID: id, OperationID: key, OperationKind: KindHumanHandoff}); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := svc.MarkOperationSuccess(ctx, key, "", "QUEUEING", ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	rows, err := svc.ListOperationsByTask(ctx, id)
	if err != nil || len(rows) != 6 {
		t.Fatalf("rows %d %v", len(rows), err)
	}
	for _, r := range rows {
		if r.CompensationStatus != CompManual {
			t.Errorf("missing manual review on %s", r.OperationID)
		}
	}
}
