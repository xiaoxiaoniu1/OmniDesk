package schedule

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

type fakeScheduleHandler struct {
	code        string
	name        string
	defaultCron string
	defaultDesc string
	execFn      func(ctx context.Context) (string, error)
}

func (f *fakeScheduleHandler) ScriptCode() string         { return f.code }
func (f *fakeScheduleHandler) DisplayName() string        { return f.name }
func (f *fakeScheduleHandler) DefaultCron() string        { return f.defaultCron }
func (f *fakeScheduleHandler) DefaultDescription() string { return f.defaultDesc }
func (f *fakeScheduleHandler) Execute(ctx context.Context) (string, error) {
	if f.execFn != nil {
		return f.execFn(ctx)
	}
	return "", nil
}

func TestCronValidation5And6Field(t *testing.T) {
	valid := []string{
		"*/5 * * * *",
		"0 8 * * 7",
		"*/30   * * * * *",
		"0 0 8 * * ?",
	}
	for _, expr := range valid {
		norm, err := NormalizeAndValidateCron(expr)
		if err != nil {
			t.Fatalf("expected cron %q valid, got err=%v", expr, err)
		}
		next, err := NextRunAt(norm, time.Now())
		if err != nil || !next.After(time.Now().Add(-time.Second)) {
			t.Fatalf("expected future NextRunAt for %q, got %v err=%v", norm, next, err)
		}
	}

	invalid := []string{
		"",
		"* * * *",
		"* * * * * * *",
		"99 * * * *",
		"0 0 31 2 *", // 2 月 31 日无可用下次触发时间
	}
	for _, expr := range invalid {
		if _, err := NormalizeAndValidateCron(expr); err == nil {
			t.Fatalf("expected cron %q to be rejected", expr)
		}
	}
}

func TestScheduleSeedingCRUDAndDispatchExecution(t *testing.T) {
	env := testutil.NewEnv(t)
	var runs atomic.Int32
	okHandler := &fakeScheduleHandler{
		code:        "im_session_maintenance",
		name:        "IM 到期会话清理",
		defaultCron: "*/30 * * * * *",
		defaultDesc: "清理过期小会话与 Outbox",
		execFn: func(ctx context.Context) (string, error) {
			runs.Add(1)
			return "", nil
		},
	}
	failHandler := &fakeScheduleHandler{
		code:        "faq_query_log_cleanup",
		name:        "FAQ 日志清理",
		defaultCron: "0 * * * *",
		defaultDesc: "清理 100% 过期_日志",
		execFn: func(ctx context.Context) (string, error) {
			return "", errors.New("disk IO timeout")
		},
	}

	svc := NewService(env.DB, okHandler, failHandler)
	svc.SetPodName("test-pod-1")
	bgCtx := context.Background()

	// 1. 首次种子化内置任务（确定性 ID + 二次调用幂等跳过）
	if err := svc.SeedBuiltInTasksIfEmpty(bgCtx); err != nil {
		t.Fatalf("SeedBuiltInTasksIfEmpty failed: %v", err)
	}
	if err := svc.SeedBuiltInTasksIfEmpty(bgCtx); err != nil {
		t.Fatalf("second SeedBuiltInTasksIfEmpty failed: %v", err)
	}
	tasks, err := svc.ListTasks(bgCtx, "", "")
	if err != nil || len(tasks) != 2 {
		t.Fatalf("expected 2 seeded tasks, got len=%d err=%v", len(tasks), err)
	}

	// 2. LIKE 通配符转义检索测试（100% 不应通配命中另一条不含 % 的记录）
	filtered, err := svc.ListTasks(bgCtx, "ENABLED", "100%")
	if err != nil || len(filtered) != 1 || filtered[0].Script != "faq_query_log_cleanup" {
		t.Fatalf("expected escaped LIKE match only faq_query_log_cleanup, got %+v err=%v", filtered, err)
	}

	// 3. 将内置任务的 next_run_at 拨到过去，验证后台 Start(ctx) 自动抢占分发与记录日志
	past := time.Now().In(time.Local).Add(-5 * time.Second).Truncate(time.Second)
	okTaskID := BuiltInTaskID("im_session_maintenance")
	failTaskID := BuiltInTaskID("faq_query_log_cleanup")
	if err := env.DB.Model(&model.ScheduleTask{}).
		Where("task_id IN ?", []string{okTaskID, failTaskID}).
		Update("next_run_at", past).Error; err != nil {
		t.Fatalf("rewind next_run_at: %v", err)
	}

	workerCtx, cancel := context.WithCancel(bgCtx)
	defer cancel()
	svc.SetPollInterval(25 * time.Millisecond)
	svc.Start(workerCtx)

	var (
		okLogs   *TaskLogPage
		failLogs *TaskLogPage
	)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		okLogs, _ = svc.ListLogs(bgCtx, okTaskID, 1, 10)
		failLogs, _ = svc.ListLogs(bgCtx, failTaskID, 1, 10)
		if runs.Load() >= 1 && okLogs != nil && okLogs.Total >= 1 && failLogs != nil && failLogs.Total >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()

	if runs.Load() < 1 {
		t.Fatalf("expected background dispatcher to execute due task")
	}

	// 校验成功与失败日志落库
	okLogs, err = svc.ListLogs(bgCtx, okTaskID, 1, 10)
	if err != nil || okLogs.Total < 1 || okLogs.Items[0].Status != LogStatusSuccess || okLogs.Items[0].Pod != "test-pod-1" {
		t.Fatalf("unexpected ok task logs: %+v err=%v", okLogs, err)
	}
	failLogs, err = svc.ListLogs(bgCtx, failTaskID, 1, 10)
	if err != nil || failLogs.Total < 1 || failLogs.Items[0].Status != LogStatusFailed {
		t.Fatalf("unexpected failed task logs: %+v err=%v", failLogs, err)
	}

	// 4. 状态切换：DISABLED 置空 next_run_at，ENABLED 重新计算 next_run_at
	toggledOff, err := svc.UpdateStatus(bgCtx, okTaskID, "DISABLED", "管理员A")
	if err != nil || toggledOff.Status != StatusDisabled || toggledOff.NextRunAt != nil {
		t.Fatalf("expected DISABLED with nil NextRunAt, got %+v err=%v", toggledOff, err)
	}
	toggledOn, err := svc.UpdateStatus(bgCtx, okTaskID, "ENABLED", "管理员A")
	if err != nil || toggledOn.Status != StatusEnabled || toggledOn.NextRunAt == nil {
		t.Fatalf("expected ENABLED with non-nil NextRunAt, got %+v err=%v", toggledOn, err)
	}
}
