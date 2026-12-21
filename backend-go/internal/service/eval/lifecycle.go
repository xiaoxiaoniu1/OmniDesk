package eval

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"go.uber.org/zap"
)

const (
	runBusy      = "当前已有正在执行的评测批次，请等待完成或取消后再发起"
	manualCancel = "管理员已手动取消评测批次"
)

// 从准入开始到终态落库、释放租约结束，始终只有一个所有者负责关闭 done。
type activeRun struct {
	id     string
	cancel context.CancelCauseFunc
	done   chan struct{}
}

func (s *Service) currentRun(id string) *activeRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil && s.active.id == id {
		return s.active
	}
	return nil
}

func (s *Service) reserve(id string) (context.Context, *activeRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, errcode.IllegalParam("评测服务已关闭")
	}
	if s.active != nil {
		return nil, nil, errcode.IllegalParam(runBusy)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	s.active = &activeRun{id: id, cancel: cancel, done: make(chan struct{})}
	return ctx, s.active, nil
}

func (s *Service) release(active *activeRun, lease *redislock.Lease) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := lease.Release(ctx); err != nil && !errors.Is(err, redislock.ErrNotOwner) {
		logger.L().Warn("评测租约释放失败", zap.String("runId", active.id))
	}
	active.cancel(nil)
	s.mu.Lock()
	s.active = nil
	close(active.done)
	s.mu.Unlock()
}

// 请求只负责提交。服务接管已入库的批次，HTTP 请求返回不会取消后续 RPC。
func (s *Service) submit(ctx context.Context, in runInput) (*RunResponse, error) {
	runCtx, active, err := s.reserve(in.run.RunID)
	if err != nil {
		return nil, err
	}
	lease, err := s.locks.Acquire(runCtx, RunLockKey, active.id, redislock.Options{Lease: 30 * time.Second, Watchdog: true})
	started := false
	defer func() {
		if !started {
			s.release(active, lease)
		}
	}()
	if errors.Is(err, redislock.ErrNotAcquired) {
		return nil, errcode.IllegalParam(runBusy)
	}
	if err != nil {
		return nil, err
	}

	// 本地准入与分布式互斥覆盖检查和插入，失败的并发请求不会留下 QUEUED 行。
	submitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(runCtx, cancel)
	defer stop()
	db := s.db.WithContext(submitCtx)
	var running int64
	if err := runningRuns(db).Count(&running).Error; err != nil {
		return nil, err
	}
	if running > 0 {
		return nil, errcode.IllegalParam(runBusy)
	}
	if err := lease.Held(submitCtx); err != nil {
		return nil, err
	}
	if err := db.Create(&in.run).Error; err != nil {
		return nil, err
	}
	dto := toRunResponse(&in.run)
	started = true
	go s.runBatch(runCtx, active, lease, in)
	return &dto, nil
}

func (s *Service) requestCancel(ctx context.Context, id string) error {
	if active := s.currentRun(id); active != nil {
		active.cancel(context.Canceled)
		return nil
	}
	if s.rdb != nil {
		value, err := s.rdb.Get(ctx, RunLockKey).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		// 兼容旧实例仅写 runID 的锁值。
		owner, _, _ := strings.Cut(value, "|")
		if owner == id {
			return s.rdb.Set(ctx, RunCancelKeyPrefix+id, "1", 2*time.Hour).Err()
		}
	}
	return runningRuns(s.db.WithContext(ctx)).Where("run_id = ?", id).
		Updates(map[string]any{"status": StatusCancelled, "error_message": manualCancel, "finished_at": time.Now()}).Error
}

// 远端取消不能等下一次打分才能生效。监视器在当前批次结束时同步回收。
func (s *Service) watchRun(ctx context.Context, active *activeRun, lease *redislock.Lease) func() {
	if s.rdb == nil {
		return func() {}
	}
	watch, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-watch.Done():
				return
			case <-lease.Lost():
				active.cancel(redislock.ErrNotOwner)
				return
			case <-tick.C:
				if s.cancelRequested(watch, active.id) {
					active.cancel(context.Canceled)
					return
				}
			}
		}
	}()
	return func() { stop(); <-done }
}

func (s *Service) cancelRequested(ctx context.Context, id string) bool {
	if s.rdb == nil {
		return false
	}
	n, err := s.rdb.Exists(ctx, RunCancelKeyPrefix+id).Result()
	return err == nil && n > 0
}
