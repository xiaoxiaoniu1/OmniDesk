package knowledge

import (
	"context"
	"errors"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
)

const (
	knowledgeWriteLockKey = "knowledge:documents:write"
	knowledgeWriteLease   = 30 * time.Second
	writeBusy             = "正在保存文档或刷新索引，请稍后重试"
)

// 保存、单篇和全量刷新共用写锁。未配置 Redis 的实例仍在本进程内互斥。
func withWriteLease[T any](ctx context.Context, s *Service, failure string, call func(context.Context) (*T, error)) (*T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.writing.TryLock() {
		return nil, errcode.IllegalParam(writeBusy)
	}
	defer s.writing.Unlock()

	lease, err := s.locks.Acquire(ctx, knowledgeWriteLockKey, redislock.NewOwner(), redislock.Options{
		Lease: knowledgeWriteLease, Watchdog: true,
	})
	if errors.Is(err, redislock.ErrNotAcquired) {
		return nil, errcode.IllegalParam(writeBusy)
	}
	if err != nil {
		return nil, errcode.Internal("知识库分布式写锁暂不可用，请检查 Redis 连接")
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := lease.Release(release); err != nil {
			logger.L().Warn("知识库写锁释放失败")
		}
	}()

	const lost = "知识库写锁已失效，请刷新确认最新状态"
	if err := lease.Held(ctx); err != nil {
		return nil, errcode.Internal(lost)
	}
	rpc, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.locks != nil {
		go func() {
			select {
			case <-lease.Lost():
				cancel()
			case <-rpc.Done():
			}
		}()
	}
	result, err := call(rpc)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	select {
	case <-lease.Lost():
		return nil, errcode.Internal(lost)
	default:
	}
	if err != nil {
		return nil, mapGRPCError(err, failure)
	}
	if err := lease.Held(ctx); err != nil {
		return nil, errcode.Internal(lost)
	}
	return result, nil
}
