package redislock

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
)

var (
	ErrNotAcquired = errors.New("redislock: lock not acquired")
	ErrNotOwner    = errors.New("redislock: lock not owned by caller")
	ErrReleased    = errors.New("redislock: lease already released")
	ErrInvalidArgs = errors.New("redislock: invalid lock arguments")
)

// Options 配置等待窗口和租期。Wait 为零时只尝试一次。
type Options struct {
	Wait          time.Duration
	Lease         time.Duration // 单次租期，最短 10 毫秒。
	Watchdog      bool          // 自动续期，丢失归属时关闭 Lost 通道。
	RetryInterval time.Duration // 默认 25 毫秒。
}

// 四个脚本共用同一段解析逻辑。只有当前持有者能修改合法的 <owner>|<count> 字符串。
const readLock = `
local value = redis.call("GET", KEYS[1])
local owner, count = string.match(value or "", "^([^|]+)|([1-9]%d*)$")
`

var (
	acquireScript = redis.NewScript(readLock + `
if value and owner ~= ARGV[1] then return 0 end
local nextCount = (tonumber(count) or 0) + 1
redis.call("SET", KEYS[1], ARGV[1] .. "|" .. nextCount, "PX", ARGV[2])
return 1
`)
	renewScript = redis.NewScript(readLock + `
if owner ~= ARGV[1] then return 0 end
return redis.call("PEXPIRE", KEYS[1], ARGV[2])
`)
	heldScript = redis.NewScript(readLock + `
if owner ~= ARGV[1] or redis.call("PTTL", KEYS[1]) <= 0 then return 0 end
return 1
`)
	releaseScript = redis.NewScript(readLock + `
if owner ~= ARGV[1] then return -1 end
local remaining = tonumber(count) - 1
if remaining == 0 then
    redis.call("DEL", KEYS[1])
else
    redis.call("SET", KEYS[1], owner .. "|" .. remaining, "PX", ARGV[2])
end
return remaining
`)
)

type Manager struct {
	client redis.Scripter
}

// New 在未配置 Redis 时使用本地空租约。
func New(client redis.Scripter) *Manager {
	if c, ok := client.(*redis.Client); ok && c == nil {
		client = nil
	}
	return &Manager{client: client}
}

func NewOwner() string { return ids.NewID() }

// Lease 表示一次加锁，重入产生的每个句柄都需单独释放。
type Lease struct {
	client redis.Scripter
	key    string
	owner  string
	ttl    time.Duration

	mu       sync.Mutex
	released bool
	stop     context.CancelCauseFunc
	done     chan struct{}
	lostCh   chan struct{}
	lostOnce sync.Once
}

func (l *Lease) Key() string   { return l.key }
func (l *Lease) Owner() string { return l.owner }

// Lost 在续期失败、上游取消或归属校验失败时关闭。正常释放不会触发通知。
func (l *Lease) Lost() <-chan struct{} { return l.lostCh }

func (l *Lease) markLost() {
	l.lostOnce.Do(func() {
		close(l.lostCh)
		if l.stop != nil {
			l.stop(ErrNotOwner)
		}
	})
}

func AcquireNoop(key, owner string) *Lease {
	return &Lease{key: key, owner: owner, lostCh: make(chan struct{})}
}

// Acquire 仅对抢锁阶段施加 Wait 超时，续期跟随调用方的原始上下文。
func (m *Manager) Acquire(ctx context.Context, key, owner string, opts Options) (*Lease, error) {
	key, owner = strings.TrimSpace(key), strings.TrimSpace(owner)
	if key == "" || owner == "" || strings.Contains(owner, "|") || opts.Lease < 10*time.Millisecond || opts.Wait < 0 {
		return nil, ErrInvalidArgs
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == nil || m.client == nil {
		return AcquireNoop(key, owner), nil
	}
	if err := m.acquire(ctx, key, owner, opts); err != nil {
		return nil, err
	}

	l := &Lease{client: m.client, key: key, owner: owner, ttl: opts.Lease, lostCh: make(chan struct{})}
	if opts.Watchdog {
		watchCtx, stop := context.WithCancelCause(ctx)
		l.stop = stop
		l.done = make(chan struct{})
		go l.watch(watchCtx)
	}
	return l, nil
}

func (m *Manager) acquire(parent context.Context, key, owner string, opts Options) error {
	ctx := parent
	if opts.Wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, opts.Wait)
		defer cancel()
	}
	interval := opts.RetryInterval
	if interval <= 0 {
		interval = 25 * time.Millisecond
	}
	var retry *time.Timer
	for ctx.Err() == nil {
		ok, err := acquireScript.Run(ctx, m.client, []string{key}, owner, opts.Lease.Milliseconds()).Int64()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return fmt.Errorf("redislock: acquire: %w", err)
		}
		if ok == 1 {
			return nil
		}
		if opts.Wait == 0 {
			return ErrNotAcquired
		}
		if retry == nil {
			retry = time.NewTimer(interval)
			defer retry.Stop()
		} else {
			retry.Reset(interval)
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
	if err := parent.Err(); err != nil {
		return err
	}
	return ErrNotAcquired
}

func (l *Lease) watch(ctx context.Context) {
	defer close(l.done)
	interval := max(l.ttl/3, 5*time.Millisecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
		case <-ticker.C:
			call, cancel := context.WithTimeout(ctx, interval)
			ok, err := renewScript.Run(call, l.client, []string{l.key}, l.owner, l.ttl.Milliseconds()).Int64()
			cancel()
			if err == nil && ok == 1 {
				continue
			}
		}
		if !errors.Is(context.Cause(ctx), ErrReleased) {
			l.markLost()
		}
		return
	}
}

// Held 在执行副作用前原子核验持有者和剩余租期。
func (l *Lease) Held(ctx context.Context) error {
	if l == nil || l.lostCh == nil {
		return ErrNotOwner
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return ErrReleased
	}
	if l.client == nil {
		return nil
	}
	select {
	case <-l.lostCh:
		return ErrNotOwner
	default:
	}
	ok, err := heldScript.Run(ctx, l.client, []string{l.key}, l.owner).Int64()
	if err != nil || ok != 1 {
		l.markLost()
		if err != nil {
			return errors.Join(ErrNotOwner, err)
		}
		return ErrNotOwner
	}
	return nil
}

// Release 先终止续期，再按持有者扣减重入计数。即使上游已取消，仍可传入独立上下文释放锁。
func (l *Lease) Release(ctx context.Context) error {
	if l == nil {
		return nil
	}
	if l.lostCh == nil {
		return ErrNotOwner
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return ErrReleased
	}
	l.released = true
	if l.client == nil {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	}
	if l.stop != nil {
		l.stop(ErrReleased)
		select {
		case <-l.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	remaining, err := releaseScript.Run(ctx, l.client, []string{l.key}, l.owner, l.ttl.Milliseconds()).Int64()
	if err != nil {
		return fmt.Errorf("redislock: release: %w", err)
	}
	if remaining < 0 {
		l.markLost()
		return ErrNotOwner
	}
	return nil
}
