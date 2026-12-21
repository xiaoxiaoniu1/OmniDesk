package ws

import (
	"bytes"
	"context"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

const numRegistryShards = 32

type sessions map[string]*Connection

// 同一身份的所有标签页落在同一分片，登记、替换和注销只需修改一份索引。
type connShard struct {
	mu        sync.RWMutex
	customers map[string]sessions
	staff     map[string]sessions
}

func (s *connShard) actors(role string) map[string]sessions {
	if role == port.ActorStaff {
		return s.staff
	}
	return s.customers
}

// Registry 管理本机分片 WebSocket 连接池与 Redis 在线路由租约。
type Registry struct {
	cfg      *config.Config
	rdb      *redis.Client
	verifier port.AuthVerifier
	shards   [numRegistryShards]connShard
}

var _ port.RealtimePort = (*Registry)(nil)

func NewRegistry(cfg *config.Config, rdb *redis.Client, verifier port.AuthVerifier) *Registry {
	r := &Registry{cfg: cfg, rdb: rdb, verifier: verifier}
	for i := range r.shards {
		r.shards[i].customers = make(map[string]sessions)
		r.shards[i].staff = make(map[string]sessions)
	}
	return r
}

func (r *Registry) shard(id string) *connShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &r.shards[h.Sum32()%numRegistryShards]
}

// Register 仅在修改本机索引时持有分片锁。路由 I/O 按连接串行。
func (r *Registry) Register(ctx context.Context, conn *Connection) {
	if conn == nil || (conn.actorType != port.ActorStaff && conn.actorType != port.ActorCustomer) {
		return
	}
	conn.routeMu.Lock()
	defer conn.routeMu.Unlock()
	if conn.closed.Load() {
		return
	}
	conn.unregistered = false
	shard := r.shard(conn.actorID)
	shard.mu.Lock()
	actors := shard.actors(conn.actorType)
	set := actors[conn.actorID]
	if set == nil {
		set = make(sessions)
		actors[conn.actorID] = set
	}
	set[conn.sessionID] = conn
	shard.mu.Unlock()
	r.writeRoute(ctx, conn, false)
}

func (r *Registry) Unregister(ctx context.Context, conn *Connection) {
	if conn == nil {
		return
	}
	conn.routeMu.Lock()
	defer conn.routeMu.Unlock()
	conn.unregistered = true
	shard := r.shard(conn.actorID)
	shard.mu.Lock()
	actors := shard.actors(conn.actorType)
	set := actors[conn.actorID]
	if set[conn.sessionID] == conn {
		delete(set, conn.sessionID)
		if len(set) == 0 {
			delete(actors, conn.actorID)
		}
	}
	shard.mu.Unlock()
	conn.authUntilMs.Store(0)
	r.deleteRoute(ctx, conn)
}

// IsAuthenticated 将缓存绑定到连接实例，避免同一 session 被替换时继承旧凭据。
func (r *Registry) IsAuthenticated(ctx context.Context, conn *Connection) bool {
	if conn == nil || conn.closed.Load() {
		return false
	}
	now := time.Now().UnixMilli()
	if now >= conn.authExpiresAtMs {
		return false
	}
	if r.verifier == nil || now < conn.authUntilMs.Load() {
		return true
	}
	if !verifyIdentity(ctx, r.verifier, conn.actorType, conn.actorID, conn.authRef) {
		return false
	}
	ttl := 5
	if r.cfg != nil && r.cfg.IM.AuthCacheSeconds > 0 {
		ttl = r.cfg.IM.AuthCacheSeconds
	}
	conn.authUntilMs.Store(min(conn.authExpiresAtMs, now+int64(ttl)*1000))
	return !conn.closed.Load() && time.Now().UnixMilli() < conn.authExpiresAtMs
}

func (r *Registry) appendActor(dst []*Connection, role, id string) []*Connection {
	if id == "" {
		return dst
	}
	shard := r.shard(id)
	shard.mu.RLock()
	for _, c := range shard.actors(role)[id] {
		dst = append(dst, c)
	}
	shard.mu.RUnlock()
	return dst
}

// DeliverToAudience 在锁内只取连接指针，鉴权与入队均在锁外完成。
func (r *Registry) DeliverToAudience(ctx context.Context, delivery port.AudienceDelivery) error {
	var targets []*Connection
	switch delivery.Audience {
	case AudienceCustomer, AudienceCustomerAssigned, AudienceCustomerAllStaff:
		targets = r.appendActor(targets, port.ActorCustomer, delivery.CustomerID)
	}
	switch delivery.Audience {
	case AudienceAssigned, AudienceCustomerAssigned:
		targets = r.appendActor(targets, port.ActorStaff, delivery.AssignedStaffID)
	case AudienceCustomerAllStaff:
		for i := range r.shards {
			shard := &r.shards[i]
			shard.mu.RLock()
			for _, set := range shard.staff {
				for _, c := range set {
					targets = append(targets, c)
				}
			}
			shard.mu.RUnlock()
		}
	}
	return r.deliver(ctx, targets, delivery.ConversationID, delivery.SkipSessionID, delivery.FrameJSON)
}

func (r *Registry) PushToCustomer(ctx context.Context, customerID string, frameJSON []byte) error {
	targets := r.appendActor(nil, port.ActorCustomer, customerID)
	return r.deliver(ctx, targets, "", "", frameJSON)
}

func (r *Registry) deliver(ctx context.Context, targets []*Connection, convID, skip string, frame []byte) error {
	if len(targets) == 0 || len(frame) == 0 {
		return nil
	}
	// 所有异步写泵共享同一份只读帧，调用方返回后可以复用原缓冲。
	owned := bytes.Clone(frame)
	for _, conn := range targets {
		if conn.sessionID == skip {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !r.IsAuthenticated(ctx, conn) {
			if err := ctx.Err(); err != nil {
				return err
			}
			conn.Close()
			continue
		}
		conn.offer(convID, owned)
	}
	return nil
}

func (r *Registry) IsStaffOnline(ctx context.Context, staffID string) bool {
	if staffID == "" {
		return false
	}
	shard := r.shard(staffID)
	shard.mu.RLock()
	local := len(shard.staff[staffID]) != 0
	shard.mu.RUnlock()
	return local || (r.rdb != nil && r.hasStaffRoute(ctx, staffID))
}

func (r *Registry) OnlineStaffIDs(ctx context.Context) []string {
	seen := make(map[string]struct{})
	for i := range r.shards {
		shard := &r.shards[i]
		shard.mu.RLock()
		for id := range shard.staff {
			seen[id] = struct{}{}
		}
		shard.mu.RUnlock()
	}
	if r.rdb != nil {
		const prefix = routeActorPref + port.ActorStaff + ":"
		iter := r.rdb.Scan(ctx, 0, prefix+"*", 100).Iterator()
		for iter.Next(ctx) {
			id := strings.TrimPrefix(iter.Val(), prefix)
			if _, ok := seen[id]; !ok && r.IsStaffOnline(ctx, id) {
				seen[id] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out
}

// CloseAll 摘除当前索引后在锁外关连接，进程退出时 Redis 路由由 TTL 回收。
func (r *Registry) CloseAll() {
	for i := range r.shards {
		shard := &r.shards[i]
		shard.mu.Lock()
		customers, staff := shard.customers, shard.staff
		shard.customers, shard.staff = make(map[string]sessions), make(map[string]sessions)
		shard.mu.Unlock()
		for _, actors := range []map[string]sessions{customers, staff} {
			for _, set := range actors {
				for _, c := range set {
					c.closeLocalOnly()
				}
			}
		}
	}
}
