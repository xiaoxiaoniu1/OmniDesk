package redislock

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb
}

func TestMutexExclusionAndWaitAcquire(t *testing.T) {
	mr, rdb := newTestRedis(t)
	mgr := New(rdb)
	ctx := context.Background()

	ownerA := NewOwner()
	ownerB := NewOwner()

	leaseA, err := mgr.Acquire(ctx, "lock:test:1", ownerA, Options{Lease: 200 * time.Millisecond})
	if err != nil {
		t.Fatalf("acquire A failed: %v", err)
	}
	// 验证底层在 Redis 中使用纯字符串存储（符合 AGENTS.md 规范）
	if gotType := mr.DB(0).Type("lock:test:1"); gotType != "string" {
		t.Fatalf("expected pure redis string storage, got %q", gotType)
	}

	// 不同 owner 非阻塞抢锁应立即返回 ErrNotAcquired
	if _, err := mgr.Acquire(ctx, "lock:test:1", ownerB, Options{Lease: 200 * time.Millisecond}); !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("expected ErrNotAcquired, got %v", err)
	}

	// 同一显式 owner 重入加锁成功，需各自释放一次
	reentrantA, err := mgr.Acquire(ctx, "lock:test:1", ownerA, Options{Lease: 200 * time.Millisecond})
	if err != nil {
		t.Fatalf("reentrant acquire A failed: %v", err)
	}

	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = reentrantA.Release(ctx)
		time.Sleep(20 * time.Millisecond)
		_ = leaseA.Release(ctx)
	}()

	// ownerB 带 Wait 等待直至 ownerA 两次均释放后成功拿锁
	leaseB, err := mgr.Acquire(ctx, "lock:test:1", ownerB, Options{
		Wait:          300 * time.Millisecond,
		Lease:         200 * time.Millisecond,
		RetryInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("wait acquire B failed: %v", err)
	}
	if err := leaseB.Held(ctx); err != nil {
		t.Fatalf("expected B held, got %v", err)
	}
	if err := leaseB.Release(ctx); err != nil {
		t.Fatalf("release B failed: %v", err)
	}
}

func TestWatchdogAutoRenewalAndLostSignal(t *testing.T) {
	mr, rdb := newTestRedis(t)
	mgr := New(rdb)
	ctx := context.Background()

	owner := NewOwner()
	lease, err := mgr.Acquire(ctx, "lock:watchdog:key", owner, Options{
		Lease:    90 * time.Millisecond,
		Watchdog: true,
	})
	if err != nil {
		t.Fatalf("acquire watchdog lock failed: %v", err)
	}

	// 等待超过初始 TTL 的 2.5 倍时间，验证后台 Watchdog 持续自动续期成功
	time.Sleep(230 * time.Millisecond)
	if err := lease.Held(ctx); err != nil {
		t.Fatalf("expected lock kept alive by watchdog, got %v", err)
	}

	// 模拟 Redis 键异常丢失/被驱逐，验证 Watchdog 在下一周期立即关闭 Lost() 通道
	mr.Del("lock:watchdog:key")
	select {
	case <-lease.Lost():
	case <-time.After(300 * time.Millisecond):
		t.Fatal("expected lease.Lost() channel closed after key eviction")
	}

	if err := lease.Held(ctx); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("expected ErrNotOwner after eviction, got %v", err)
	}
	if err := lease.Release(ctx); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("expected Release to report ErrNotOwner, got %v", err)
	}
}
