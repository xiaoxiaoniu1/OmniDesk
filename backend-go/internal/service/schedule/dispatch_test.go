package schedule

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/eval"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestDispatchRejectsStaleConfigAndBusyLease(t *testing.T) {
	env := testutil.NewEnv(t)
	ctx := context.Background()
	evaluator := eval.NewService(env.DB, env.RDB, config.EvalConfig{}, nil, nil, nil)
	defer evaluator.Close()
	var ran atomic.Int32
	h := &fakeScheduleHandler{code: "new", execFn: func(context.Context) (string, error) { ran.Add(1); return "", nil }}
	a := NewService(env.DB, evaluator.ScheduleHandlers()...)
	b := NewService(env.DB, evaluator.ScheduleHandlers()...)
	for _, svc := range []*Service{a, b} {
		svc.RegisterHandler(h)
	}
	past := time.Now().Add(-time.Minute).Truncate(time.Second)
	task := model.ScheduleTask{TaskID: "task", Script: "old", Status: StatusEnabled, Cron: "* * * * *", NextRunAt: &past}
	if err := env.DB.Create(&task).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.DB.Model(&model.ScheduleTask{}).Where("task_id = ?", task.TaskID).Update("script", "new").Error; err != nil {
		t.Fatal(err)
	}
	if lease, ok := a.claim(ctx, task, time.Now()); ok {
		releaseLease(lease)
		t.Fatal("stale script claimed")
	}
	task.Script = "new"
	lease, ok := a.claim(ctx, task, time.Now())
	if !ok {
		t.Fatal("expected claim")
	}
	// 模拟下一次触发时间已到，但另一实例尚未执行完毕。
	if err := env.DB.Model(&task).Update("next_run_at", past).Error; err != nil {
		t.Fatal(err)
	}
	n := b.DispatchOnce(ctx)
	releaseLease(lease)
	if n != 0 || ran.Load() != 0 {
		t.Fatal("ran while other instance owned the lock")
	}
	if b.DispatchOnce(ctx) != 1 || ran.Load() != 1 || a.DispatchOnce(ctx) != 0 {
		t.Fatal("missed or duplicate execution")
	}
}

func TestLeaseLossCancelsHandlerAndPersistsFailure(t *testing.T) {
	env := testutil.NewEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	lease, err := redislock.New(env.RDB).Acquire(ctx, "watch", "owner", redislock.Options{Lease: 120 * time.Millisecond, Watchdog: true})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLease(lease)
	var cause error
	h := &fakeScheduleHandler{code: "watch", execFn: func(ctx context.Context) (string, error) {
		env.MiniRedis.Del("watch")
		<-ctx.Done()
		cause = context.Cause(ctx)
		return "ignored", nil
	}}
	svc := NewService(env.DB, h)
	svc.runClaimedTask(ctx, model.ScheduleTask{Script: h.code, TaskID: "watch"}, lease, time.Now())
	if !errors.Is(cause, redislock.ErrNotOwner) {
		t.Fatalf("cause %v", cause)
	}
	var log model.ScheduleTaskLog
	if err := env.DB.First(&log).Error; err != nil || log.Status != LogStatusFailed || log.FinishedAt == nil {
		t.Fatalf("log %+v %v", log, err)
	}
}

func TestConcurrentChangesDuringPolling(t *testing.T) {
	env := testutil.NewEnv(t)
	h := &fakeScheduleHandler{code: "job", execFn: func(context.Context) (string, error) { panic("test") }}
	svc := NewService(env.DB, h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task, err := svc.CreateTask(ctx, "*/15 * * * *", "job", "100%_!", "ENABLED", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.DB.Model(&model.ScheduleTask{}).Where("task_id = ?", task.TaskID).Update("next_run_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	if svc.DispatchOnce(ctx) != 1 {
		t.Fatal("expected dispatch")
	}
	logs, err := svc.ListLogs(ctx, task.TaskID, 1, 1)
	if err != nil || logs.Total != 1 || logs.Items[0].Status != LogStatusFailed || len(svc.workerSem) != 0 {
		t.Fatalf("panic cleanup %+v %v", logs, err)
	}
	svc.Start(ctx)
	peer := NewService(env.DB, h)
	var wg sync.WaitGroup
	for _, svc := range []*Service{svc, peer, svc, peer} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				svc.RegisterHandler(h)
				svc.SetPollInterval(time.Millisecond)
				svc.SetLogRetentionDays(i)
				svc.SetPodName("test")
				svc.Start(ctx)
				if len(svc.ListScripts()) != 1 {
					t.Error("duplicate scripts")
				}
				if _, err := svc.PurgeExpiredLogs(ctx); err != nil {
					t.Error(err)
				}
				if _, err := svc.UpdateTask(ctx, task.TaskID, "*/3 * * * *", "job", "", "DISABLED", ""); err != nil {
					t.Error(err)
				}
				if _, err := svc.UpdateStatus(ctx, task.TaskID, "ENABLED", "admin"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	rows, err := svc.ListTasks(ctx, "", "")
	if err != nil || len(rows) != 1 || rows[0].Description != "" || rows[0].NextRunAt == nil || rows[0].NextRunAt.Minute()%3 != 0 {
		t.Fatalf("final state %+v %v", rows, err)
	}
}
