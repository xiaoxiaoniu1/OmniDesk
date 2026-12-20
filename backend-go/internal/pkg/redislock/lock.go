package redislock

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
)

var (
	// ErrNotAcquired 表示在等待窗口内未能抢到分布式锁。
	ErrNotAcquired = errors.New("redislock: lock not acquired")
	// ErrNotOwner 表示当前句柄已失去锁归属权（超时或被驱逐）。
	ErrNotOwner = errors.New("redislock: lock not owned by caller")
	// ErrReleased 表示当前锁句柄已显式释放。
	ErrReleased = errors.New("redislock: lease already released")
	// ErrInvalidArgs 表示加锁参数不合法。
	ErrInvalidArgs = errors.New("redislock: invalid lock arguments")
)

// Options 配置分布式锁的等待时间、单次租期与 Watchdog 自动续期开关。
type Options struct {
	// Wait 为抢锁最大等待时长；<= 0 表示立即返回（非阻塞 TryLock）。
	Wait time.Duration
	// Lease 为单次 Redis 过期保护时间（实例宕机或断网后的最大自动释放窗口）。
	Lease time.Duration
	// Watchdog 开启后在后台按 Lease/3 周期自动续期，续期失败时主动关闭 Lease.Lost() 通道。
	Watchdog bool
	// RetryInterval 为阻塞等待抢锁时的轮询退避间隔，默认 25ms。
	RetryInterval time.Duration
}

// Pure-String Lua scripts: value format is "<owner>|<reentrant_count>".
var (
	acquireScript = redis.NewScript(`
local current = redis.call("GET", KEYS[1])
if not current then
	redis.call("SET", KEYS[1], ARGV[1] .. "|1", "PX", ARGV[2])
	return 1
end
local sep = string.find(current, "|", 1, true)
if sep then
	local owner = string.sub(current, 1, sep - 1)
	if owner == ARGV[1] then
		local count = tonumber(string.sub(current, sep + 1)) or 1
		redis.call("SET", KEYS[1], ARGV[1] .. "|" .. tostring(count + 1), "PX", ARGV[2])
		return 1
	end
end
return 0
`)

	renewScript = redis.NewScript(`
local current = redis.call("GET", KEYS[1])
if not current then
	return 0
end
local sep = string.find(current, "|", 1, true)
if sep and string.sub(current, 1, sep - 1) == ARGV[1] then
	return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

	heldScript = redis.NewScript(`
local current = redis.call("GET", KEYS[1])
if not current then
	return 0
end
local sep = string.find(current, "|", 1, true)
if sep and string.sub(current, 1, sep - 1) == ARGV[1] and redis.call("PTTL", KEYS[1]) > 0 then
	return 1
end
return 0
`)

	releaseScript = redis.NewScript(`
local current = redis.call("GET", KEYS[1])
if not current then
	return -1
end
local sep = string.find(current, "|", 1, true)
if not sep or string.sub(current, 1, sep - 1) ~= ARGV[1] then
	return -1
end
local count = (tonumber(string.sub(current, sep + 1)) or 1) - 1
if count > 0 then
	redis.call("SET", KEYS[1], ARGV[1] .. "|" .. tostring(count), "PX", ARGV[2])
	return count
end
redis.call("DEL", KEYS[1])
return 0
`)
)

// Manager 封装基于纯字符串值与原子 Lua 脚本的 Redis 分布式锁管理器。
type Manager struct {
	client redis.Scripter
}

// New 创建分布式锁管理器；当 client 为 nil 时可用于无 Redis 本地降级模式。
func New(client redis.Scripter) *Manager {
	return &Manager{client: client}
}

// NewOwner 生成不含竖线分隔符的随机唯一锁持有者标识。
func NewOwner() string {
	return ids.NewID()
}

// Lease 表示一次成功获取的分布式锁租约句柄。
// 若开启 Watchdog，后台续期协程会在失去锁归属权时自动关闭 Lost() 通道，供业务侧 select 即时中止慢任务。
type Lease struct {
	manager  *Manager
	key      string
	owner    string
	ttl      time.Duration
	noop     bool
	mu       sync.Mutex
	released bool
	stopCh   chan struct{}
	doneCh   chan struct{}
	lostCh   chan struct{}
	lostOnce sync.Once
}

// Key 返回锁对应的 Redis 键名。
func (l *Lease) Key() string { return l.key }

// Owner 返回锁持有者标识。
func (l *Lease) Owner() string { return l.owner }

// Lost 返回锁归属权丢失通知通道；当 Watchdog 续期失败或校验发现锁丢失时该通道会被关闭。
func (l *Lease) Lost() <-chan struct{} { return l.lostCh }

func (l *Lease) markLost() {
	l.lostOnce.Do(func() {
		close(l.lostCh)
	})
}

// AcquireNoop 返回本地无 Redis 环境下的空操作租约句柄（保持业务代码调用路径一致）。
func AcquireNoop(key, owner string) *Lease {
	done := make(chan struct{})
	close(done)
	return &Lease{
		key:    key,
		owner:  owner,
		noop:   true,
		stopCh: make(chan struct{}),
		doneCh: done,
		lostCh: make(chan struct{}),
	}
}

// Acquire 尝试获取指定 key 的分布式锁；若设置了 Options.Wait > 0，则在超时或 ctx 取消前按退避周期重试。
func (m *Manager) Acquire(ctx context.Context, key, owner string, opts Options) (*Lease, error) {
	key = strings.TrimSpace(key)
	owner = strings.TrimSpace(owner)
	if key == "" || owner == "" || strings.Contains(owner, "|") || opts.Lease < 10*time.Millisecond || opts.Wait < 0 {
		return nil, ErrInvalidArgs
	}
	if m == nil || m.client == nil {
		return AcquireNoop(key, owner), nil
	}

	retryInterval := opts.RetryInterval
	if retryInterval <= 0 {
		retryInterval = 25 * time.Millisecond
	}
	leaseMs := opts.Lease.Milliseconds()
	deadline := time.Now().Add(opts.Wait)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := acquireScript.Run(ctx, m.client, []string{key}, owner, leaseMs).Int64()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		if res == 1 {
			lease := &Lease{
				manager: m,
				key:     key,
				owner:   owner,
				ttl:     opts.Lease,
				stopCh:  make(chan struct{}),
				doneCh:  make(chan struct{}),
				lostCh:  make(chan struct{}),
			}
			if opts.Watchdog {
				go lease.watch(ctx)
			} else {
				close(lease.doneCh)
			}
			return lease, nil
		}

		remaining := time.Until(deadline)
		if opts.Wait <= 0 || remaining <= 0 {
			return nil, ErrNotAcquired
		}
		sleepDur := retryInterval
		if remaining < sleepDur {
			sleepDur = remaining
		}
		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (l *Lease) watch(parentCtx context.Context) {
	defer close(l.doneCh)
	interval := l.ttl / 3
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	leaseMs := l.ttl.Milliseconds()
	for {
		select {
		case <-l.stopCh:
			return
		case <-parentCtx.Done():
			l.markLost()
			return
		case <-ticker.C:
			callCtx, cancel := context.WithTimeout(parentCtx, max(interval, 50*time.Millisecond))
			ok, err := renewScript.Run(callCtx, l.manager.client, []string{l.key}, l.owner, leaseMs).Int64()
			cancel()
			if err != nil || ok != 1 {
				l.markLost()
				return
			}
		}
	}
}

// Held 在执行关键副作用前向 Redis 原子核验当前 owner 是否仍持有锁且剩余 PTTL > 0。
func (l *Lease) Held(ctx context.Context) error {
	if l == nil {
		return ErrNotOwner
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return ErrReleased
	}
	if l.noop {
		return nil
	}
	select {
	case <-l.lostCh:
		return ErrNotOwner
	default:
	}
	ok, err := heldScript.Run(ctx, l.manager.client, []string{l.key}, l.owner).Int64()
	if err != nil || ok != 1 {
		l.markLost()
		return ErrNotOwner
	}
	return nil
}

// Release 先同步终止 Watchdog 续期协程，再通过原子 Lua 脚本核对 owner 后扣减重入计数或删除锁键。
func (l *Lease) Release(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return ErrReleased
	}
	l.released = true
	close(l.stopCh)
	<-l.doneCh

	if l.noop {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	}
	res, err := releaseScript.Run(ctx, l.manager.client, []string{l.key}, l.owner, l.ttl.Milliseconds()).Int64()
	if err != nil {
		return err
	}
	if res < 0 {
		l.markLost()
		return ErrNotOwner
	}
	return nil
}
