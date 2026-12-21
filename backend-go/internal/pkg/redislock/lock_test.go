package redislock

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestRedis(t *testing.T) (*miniredis.Miniredis, *Manager) {
	t.Helper()
	mr := miniredis.NewMiniRedis()
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{
		Dialer: func(context.Context, string, string) (net.Conn, error) { return mr.Dial() },
	})
	t.Cleanup(func() { _ = client.Close() })
	return mr, New(client)
}

func TestMutexExclusionAndWaitAcquire(t *testing.T) {
	mr, mgr := newTestRedis(t)
	ctx := t.Context()
	const key = "lock:mutex"
	owner := NewOwner()
	opts := Options{Lease: time.Second}
	acquire := func() *Lease {
		t.Helper()
		lease, err := mgr.Acquire(ctx, key, owner, opts)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	check := func(want string) {
		t.Helper()
		if got, err := mr.Get(key); err != nil || got != owner+want {
			t.Fatalf("unexpected lock value %q: %v", got, err)
		}
	}
	first := acquire()
	check("|1")
	if _, err := mgr.Acquire(ctx, key, NewOwner(), opts); !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("contended acquire: %v", err)
	}
	second := acquire()
	check("|2")
	if err := second.Release(ctx); err != nil {
		t.Fatal(err)
	}
	check("|1")
	if err := second.Held(ctx); !errors.Is(err, ErrReleased) {
		t.Fatalf("released lease: %v", err)
	}
	opts.Wait = 20 * time.Millisecond
	if _, err := mgr.Acquire(ctx, key, NewOwner(), opts); !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("wait timeout: %v", err)
	}
	opts.Wait = 2 * time.Second
	deadline, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if _, err := mgr.Acquire(deadline, key, NewOwner(), opts); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller deadline: %v", err)
	}

	result := make(chan error, 1)
	go func() {
		lease, err := mgr.Acquire(ctx, key, NewOwner(), opts)
		if err == nil {
			err = errors.Join(lease.Held(ctx), lease.Release(ctx))
		}
		result <- err
	}()
	if err := first.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil || mr.Exists(key) {
		t.Fatalf("waiter failed: %v", err)
	}
}

func TestWatchdogAutoRenewalAndLostSignal(t *testing.T) {
	mr, mgr := newTestRedis(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const ttl = 150 * time.Millisecond
	lease, err := mgr.Acquire(ctx, "lock:watch", NewOwner(), Options{Lease: ttl, Watchdog: true, Wait: time.Second})
	if err != nil {
		t.Fatal(err)
	}

	// miniredis 默认不随墙上时间过期，推进时钟后必须观察到 TTL 被重新填满。
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for range 2 {
		mr.FastForward(100 * time.Millisecond)
		for mr.TTL(lease.Key()) != ttl {
			select {
			case <-ctx.Done():
				t.Fatal("watchdog did not renew the lease")
			case <-poll.C:
			}
		}
	}
	if err := lease.Held(ctx); err != nil {
		t.Fatal(err)
	}
	mr.Del(lease.Key())
	if err := mr.Set(lease.Key(), "successor|1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lease.Lost():
	case <-ctx.Done():
		t.Fatal("missing lost signal")
	}
	if err := lease.Held(ctx); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("held: %v", err)
	}
	if err := lease.Release(ctx); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("release: %v", err)
	}
	if got, err := mr.Get(lease.Key()); err != nil || got != "successor|1" {
		t.Fatalf("successor changed: %q %v", got, err)
	}
}

func TestConcurrentReleaseStopsWatchdog(t *testing.T) {
	mr, mgr := newTestRedis(t)
	ctx := t.Context()
	lease, err := mgr.Acquire(ctx, "lock:release", NewOwner(), Options{Lease: time.Second, Watchdog: true, Wait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	const n = 16
	results := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := lease.Held(ctx); err != nil && !errors.Is(err, ErrReleased) {
				t.Errorf("held: %v", err)
			}
			results <- lease.Release(ctx)
		}()
	}
	wg.Wait()
	close(results)
	var released int
	for err := range results {
		if err == nil {
			released++
		} else if !errors.Is(err, ErrReleased) {
			t.Errorf("release: %v", err)
		}
	}
	if released != 1 || mr.Exists(lease.Key()) {
		t.Fatalf("successful releases = %d", released)
	}
	select {
	case <-lease.Lost():
		t.Fatal("explicit release reported as lost")
	default:
	}
}

func TestCancellationAndInvalidLease(t *testing.T) {
	_, mgr := newTestRedis(t)
	ctx, cancel := context.WithCancel(t.Context())
	opts := Options{Lease: time.Second, Watchdog: true}
	lease, err := mgr.Acquire(ctx, "lock:cancel", "owner", opts)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	timeout, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	select {
	case <-lease.Lost():
	case <-timeout.Done():
		t.Fatal("parent cancellation did not stop renewal")
	}
	if err := lease.Release(timeout); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Acquire(ctx, "k", "owner", opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquire: %v", err)
	}
	if _, err := mgr.Acquire(t.Context(), "k", "a|b", opts); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("invalid owner: %v", err)
	}
	var empty Lease
	if err := empty.Held(t.Context()); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("empty lease: %v", err)
	}
	if err := empty.Release(t.Context()); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("release empty lease: %v", err)
	}
	var client *redis.Client
	noop, err := New(client).Acquire(t.Context(), "local", "owner", opts)
	if err != nil || noop.Held(t.Context()) != nil || noop.Release(t.Context()) != nil {
		t.Fatal("local lease failed")
	}
}
