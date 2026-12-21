package schedule

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"go.uber.org/zap"
)

// Start 同一实例只保留一个轮询器，调用方取消 ctx 后可再次启动。
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	if ctx.Err() != nil || (s.polling != nil && s.polling.Err() == nil) {
		s.mu.Unlock()
		return
	}
	s.polling = ctx
	s.mu.Unlock()
	go s.poll(ctx)
}

func (s *Service) poll(ctx context.Context) {
	poll := time.NewTicker(s.interval())
	defer poll.Stop()
	purge := time.NewTicker(time.Hour)
	defer purge.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.pollChanged:
			poll.Reset(s.interval())
		case <-poll.C:
			s.DispatchOnce(ctx)
		case <-purge.C:
			if _, err := s.PurgeExpiredLogs(ctx); err != nil && ctx.Err() == nil {
				logger.L().Warn("清理定时任务日志失败", zap.Error(err))
			}
		}
	}
}

// DispatchOnce 立即分发到期任务。先预留执行槽位，池满时保留下次轮询机会。
func (s *Service) DispatchOnce(ctx context.Context) int {
	now := time.Now()
	var tasks []model.ScheduleTask
	if err := s.db.WithContext(ctx).
		Where("status = ? AND next_run_at <= ?", StatusEnabled, now).
		Order("next_run_at ASC, id ASC").Limit(defaultDispatchBatch).Find(&tasks).Error; err != nil {
		if ctx.Err() == nil {
			logger.L().Warn("扫描定时任务失败", zap.Error(err))
		}
		return 0
	}
	claimed := 0
	for _, task := range tasks {
		select {
		case s.workerSem <- struct{}{}:
		default:
			return claimed
		}
		lease, ok := s.claim(ctx, task, now)
		if !ok {
			<-s.workerSem
			if ctx.Err() != nil {
				break
			}
			continue
		}
		claimed++
		execute := func() {
			defer func() { <-s.workerSem }()
			defer releaseLease(lease)
			s.runClaimedTask(ctx, task, lease, now)
		}
		if s.isSQLite {
			execute()
		} else {
			go execute()
		}
	}
	return claimed
}

// Redis 租约覆盖脚本的完整执行期。数据库 CAS 还要核对旧配置，
// 即使新旧 cron 恰好有相同的 next_run_at，也不能执行旧脚本。
func (s *Service) claim(ctx context.Context, task model.ScheduleTask, now time.Time) (*redislock.Lease, bool) {
	next, err := NextRunAt(task.Cron, now)
	if err != nil {
		logger.L().Warn("无法计算下次触发时间", zap.String("taskId", task.TaskID))
		return nil, false
	}
	lease, err := s.locks.Acquire(ctx, "schedule:task:lock:"+task.TaskID, redislock.NewOwner(), redislock.Options{
		Lease: 30 * time.Second, Watchdog: true,
	})
	if err != nil {
		if !errors.Is(err, redislock.ErrNotAcquired) && ctx.Err() == nil {
			logger.L().Warn("获取调度锁失败", zap.String("taskId", task.TaskID), zap.Error(err))
		}
		return nil, false
	}
	res := s.db.WithContext(ctx).Model(&model.ScheduleTask{}).
		Where("id = ? AND status = ? AND next_run_at = ? AND cron = ? AND script = ?",
			task.ID, StatusEnabled, task.NextRunAt, task.Cron, task.Script).
		Updates(map[string]any{"next_run_at": next, "last_run_at": now})
	if res.Error != nil || res.RowsAffected == 0 {
		releaseLease(lease)
		if res.Error != nil && ctx.Err() == nil {
			logger.L().Warn("调度抢占失败", zap.String("taskId", task.TaskID), zap.Error(res.Error))
		}
		return nil, false
	}
	return lease, true
}

func releaseLease(lease *redislock.Lease) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := lease.Release(ctx); err != nil && !errors.Is(err, redislock.ErrNotOwner) {
		logger.L().Warn("释放调度锁失败", zap.Error(err))
	}
}

func (s *Service) runClaimedTask(ctx context.Context, task model.ScheduleTask, lease *redislock.Lease, start time.Time) {
	msg, err := s.execute(ctx, task.Script, lease)
	finish := time.Now()
	status := LogStatusSuccess
	result := "任务正常结束，未发现error"
	if err != nil {
		status = LogStatusFailed
		result = "任务执行失败: " + summarizeError(err)
	} else if trimmed := strings.TrimSpace(msg); trimmed != "" {
		result += ": " + trimmed
	}
	s.persistLog(ctx, task, start, finish, status, finish.Format(resultTimeLayout)+"("+result+")")
}

func (s *Service) execute(parent context.Context, script string, lease *redislock.Lease) (msg string, err error) {
	h := s.handler(script)
	if h == nil {
		return "", fmt.Errorf("未找到已注册的任务脚本: %s", script)
	}
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-lease.Lost():
			cancel(redislock.ErrNotOwner)
		case <-ctx.Done():
		}
	}()
	defer func() {
		cancel(nil)
		<-done
		if recover() != nil {
			err = errors.New("panic")
		}
	}()
	if err := lease.Held(ctx); err != nil {
		return "", err
	}
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	msg, err = h.Execute(ctx)
	if cause := context.Cause(ctx); cause != nil {
		return "", cause
	}
	if err == nil {
		err = lease.Held(ctx)
	}
	return msg, err
}
