package ws

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

const (
	numRegistryShards = 32
	routeSessionPref  = "im:route:session:"
	routeActorPref    = "im:route:actor:"
	gatewayNodeID     = "go-gateway"
)

type routeRecord struct {
	ActorType  string `json:"actor_type"`
	ActorID    string `json:"actor_id"`
	GatewayID  string `json:"gateway_id"`
	LeaseToken string `json:"lease_token"`
}

type connShard struct {
	mu    sync.RWMutex
	conns map[string]*Connection
}

// Registry 管理本机分片 WebSocket 连接池与 Redis 在线路由租约（im:route:...），实现 port.RealtimePort。
type Registry struct {
	cfg      *config.Config
	rdb      *redis.Client
	verifier port.AuthVerifier

	shards [numRegistryShards]connShard

	actorMu      sync.RWMutex
	byActor      map[string]map[string]*Connection // "CUSTOMER:<id>" / "STAFF:<id>" -> sessionID -> *Connection
	staffByActor map[string]map[string]*Connection // staffID -> sessionID -> *Connection

	authCacheMu sync.RWMutex
	authUntilMs map[string]int64
}

var _ port.RealtimePort = (*Registry)(nil)

// NewRegistry 创建并发分片 WebSocket 连接注册表与在线路由管理器。
func NewRegistry(cfg *config.Config, rdb *redis.Client, verifier port.AuthVerifier) *Registry {
	r := &Registry{
		cfg:          cfg,
		rdb:          rdb,
		verifier:     verifier,
		byActor:      make(map[string]map[string]*Connection),
		staffByActor: make(map[string]map[string]*Connection),
		authUntilMs:  make(map[string]int64),
	}
	for i := 0; i < numRegistryShards; i++ {
		r.shards[i].conns = make(map[string]*Connection)
	}
	return r
}

func shardIndex(sessionID string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sessionID))
	return h.Sum32() % numRegistryShards
}

func actorKey(actorType, actorID string) string {
	return actorType + ":" + actorID
}

func (r *Registry) routeTTL() time.Duration {
	sec := 90
	if r.cfg != nil && r.cfg.IM.SessionTTLSeconds > 0 {
		sec = r.cfg.IM.SessionTTLSeconds
	}
	return time.Duration(sec) * time.Second
}

func (r *Registry) authCacheTTLMs() int64 {
	sec := 5
	if r.cfg != nil && r.cfg.IM.AuthCacheSeconds > 0 {
		sec = r.cfg.IM.AuthCacheSeconds
	}
	return int64(sec) * 1000
}

// Register 登记已升级的新连接并写入 Redis 在线路由租约。
func (r *Registry) Register(ctx context.Context, conn *Connection) {
	if conn == nil {
		return
	}
	idx := shardIndex(conn.SessionID())
	r.shards[idx].mu.Lock()
	r.shards[idx].conns[conn.SessionID()] = conn
	r.shards[idx].mu.Unlock()

	key := actorKey(conn.ActorType(), conn.ActorID())
	r.actorMu.Lock()
	if r.byActor[key] == nil {
		r.byActor[key] = make(map[string]*Connection)
	}
	r.byActor[key][conn.SessionID()] = conn
	if conn.ActorType() == port.ActorStaff {
		if r.staffByActor[conn.ActorID()] == nil {
			r.staffByActor[conn.ActorID()] = make(map[string]*Connection)
		}
		r.staffByActor[conn.ActorID()][conn.SessionID()] = conn
	}
	r.actorMu.Unlock()

	r.SaveRoute(ctx, conn)
}

// Unregister 从本机连接池移除连接并按 lease_token 清理 Redis 在线路由。
func (r *Registry) Unregister(ctx context.Context, conn *Connection) {
	if conn == nil {
		return
	}
	idx := shardIndex(conn.SessionID())
	r.shards[idx].mu.Lock()
	if cur, ok := r.shards[idx].conns[conn.SessionID()]; ok && cur == conn {
		delete(r.shards[idx].conns, conn.SessionID())
	}
	r.shards[idx].mu.Unlock()

	key := actorKey(conn.ActorType(), conn.ActorID())
	r.actorMu.Lock()
	if set := r.byActor[key]; set != nil {
		if cur, ok := set[conn.SessionID()]; ok && cur == conn {
			delete(set, conn.SessionID())
		}
		if len(set) == 0 {
			delete(r.byActor, key)
		}
	}
	if conn.ActorType() == port.ActorStaff {
		if set := r.staffByActor[conn.ActorID()]; set != nil {
			if cur, ok := set[conn.SessionID()]; ok && cur == conn {
				delete(set, conn.SessionID())
			}
			if len(set) == 0 {
				delete(r.staffByActor, conn.ActorID())
			}
		}
	}
	r.actorMu.Unlock()

	r.authCacheMu.Lock()
	delete(r.authUntilMs, conn.SessionID())
	r.authCacheMu.Unlock()

	r.DeleteRoute(ctx, conn)
}

// SaveRoute 写入 Redis 在线路由租约（im:route:session:<sid> 与 im:route:actor:<type>:<id>）。
func (r *Registry) SaveRoute(ctx context.Context, conn *Connection) {
	if r.rdb == nil || conn == nil {
		return
	}
	ttl := r.routeTTL()
	rec := routeRecord{
		ActorType:  conn.ActorType(),
		ActorID:    conn.ActorID(),
		GatewayID:  gatewayNodeID,
		LeaseToken: conn.LeaseToken(),
	}
	raw, _ := json.Marshal(rec)
	sessKey := routeSessionPref + conn.SessionID()
	actKey := routeActorPref + conn.ActorType() + ":" + conn.ActorID()

	pipe := r.rdb.Pipeline()
	pipe.Set(ctx, sessKey, string(raw), ttl)
	pipe.SAdd(ctx, actKey, conn.SessionID())
	pipe.Expire(ctx, actKey, ttl)
	_, _ = pipe.Exec(ctx)
}

// RefreshRoute 续期 Redis 在线路由租约；若键已过期则补登记，若 lease_token 不一致则跳过。
func (r *Registry) RefreshRoute(ctx context.Context, conn *Connection) {
	if r.rdb == nil || conn == nil {
		return
	}
	sessKey := routeSessionPref + conn.SessionID()
	raw, err := r.rdb.Get(ctx, sessKey).Result()
	if err == redis.Nil || raw == "" {
		r.SaveRoute(ctx, conn)
		return
	}
	if err != nil {
		return
	}
	var rec routeRecord
	if json.Unmarshal([]byte(raw), &rec) != nil || rec.LeaseToken != conn.LeaseToken() {
		return
	}
	ttl := r.routeTTL()
	actKey := routeActorPref + conn.ActorType() + ":" + conn.ActorID()
	pipe := r.rdb.Pipeline()
	pipe.Expire(ctx, sessKey, ttl)
	pipe.Expire(ctx, actKey, ttl)
	_, _ = pipe.Exec(ctx)
}

// DeleteRoute 按 lease_token 安全移除断开连接的在线路由。
func (r *Registry) DeleteRoute(ctx context.Context, conn *Connection) {
	if r.rdb == nil || conn == nil {
		return
	}
	sessKey := routeSessionPref + conn.SessionID()
	raw, err := r.rdb.Get(ctx, sessKey).Result()
	if err == nil && raw != "" {
		var rec routeRecord
		if json.Unmarshal([]byte(raw), &rec) == nil && rec.LeaseToken == conn.LeaseToken() {
			_ = r.rdb.Del(ctx, sessKey).Err()
		}
	}
	actKey := routeActorPref + conn.ActorType() + ":" + conn.ActorID()
	_ = r.rdb.SRem(ctx, actKey, conn.SessionID()).Err()
}

// IsAuthenticated 复核连接关联的访问令牌仍然有效，带秒级本地缓存降低广播扇出开销。
func (r *Registry) IsAuthenticated(ctx context.Context, conn *Connection) bool {
	if conn == nil {
		return false
	}
	nowMs := time.Now().UnixMilli()
	if conn.AuthExpiresAtMs() <= nowMs {
		r.evictAuthCache(conn.SessionID())
		return false
	}
	if r.verifier == nil {
		return true
	}

	r.authCacheMu.RLock()
	until, ok := r.authUntilMs[conn.SessionID()]
	r.authCacheMu.RUnlock()
	if ok && until > nowMs {
		return true
	}

	valid := r.verifyNow(ctx, conn)
	if valid {
		ttlMs := r.authCacheTTLMs()
		if ttlMs > 0 {
			r.authCacheMu.Lock()
			r.authUntilMs[conn.SessionID()] = nowMs + ttlMs
			r.authCacheMu.Unlock()
		}
	} else {
		r.evictAuthCache(conn.SessionID())
	}
	return valid
}

func (r *Registry) evictAuthCache(sessionID string) {
	r.authCacheMu.Lock()
	delete(r.authUntilMs, sessionID)
	r.authCacheMu.Unlock()
}

func (r *Registry) verifyNow(ctx context.Context, conn *Connection) bool {
	switch conn.ActorType() {
	case port.ActorCustomer:
		ident, err := r.verifier.VerifyCustomerAccessToken(ctx, conn.AuthRef())
		return err == nil && ident != nil && ident.UserID == conn.ActorID()
	case port.ActorStaff:
		ident, err := r.verifier.VerifyAdminAccessToken(ctx, conn.AuthRef())
		return err == nil && ident != nil && ident.UserID == conn.ActorID()
	default:
		return false
	}
}

// DeliverToAudience 按受众范围（CUSTOMER / ASSIGNED / CUSTOMER_ASSIGNED / CUSTOMER_ALL_STAFF）扇出帧，支持多标签页与 SkipSessionID。
func (r *Registry) DeliverToAudience(ctx context.Context, delivery port.AudienceDelivery) error {
	targets := make(map[string]*Connection)

	r.actorMu.RLock()
	if includesCustomer(delivery.Audience) && delivery.CustomerID != "" {
		for sid, c := range r.byActor[actorKey(port.ActorCustomer, delivery.CustomerID)] {
			targets[sid] = c
		}
	}
	if includesAssigned(delivery.Audience) && delivery.AssignedStaffID != "" {
		for sid, c := range r.byActor[actorKey(port.ActorStaff, delivery.AssignedStaffID)] {
			targets[sid] = c
		}
	}
	if delivery.Audience == AudienceCustomerAllStaff {
		for _, set := range r.staffByActor {
			for sid, c := range set {
				targets[sid] = c
			}
		}
	}
	r.actorMu.RUnlock()

	if delivery.SkipSessionID != "" {
		delete(targets, delivery.SkipSessionID)
	}

	for _, conn := range targets {
		if !r.IsAuthenticated(ctx, conn) {
			conn.Close()
			continue
		}
		conn.Offer(delivery.ConversationID, delivery.FrameJSON)
	}
	return nil
}

// PushToCustomer 向指定客户的所有活跃标签页直接推送实时帧（如 ai.message.delta）。
func (r *Registry) PushToCustomer(ctx context.Context, customerID string, frameJSON []byte) error {
	if customerID == "" || len(frameJSON) == 0 {
		return nil
	}
	var targets []*Connection
	r.actorMu.RLock()
	for _, c := range r.byActor[actorKey(port.ActorCustomer, customerID)] {
		targets = append(targets, c)
	}
	r.actorMu.RUnlock()

	for _, conn := range targets {
		if !r.IsAuthenticated(ctx, conn) {
			conn.Close()
			continue
		}
		conn.Offer("", frameJSON)
	}
	return nil
}

// IsStaffOnline 检查指定坐席是否有活跃本机连接或未过期的 Redis 在线路由租约。
func (r *Registry) IsStaffOnline(ctx context.Context, staffID string) bool {
	if staffID == "" {
		return false
	}
	r.actorMu.RLock()
	localCount := len(r.staffByActor[staffID])
	r.actorMu.RUnlock()
	if localCount > 0 {
		return true
	}
	if r.rdb == nil {
		return false
	}
	actKey := routeActorPref + port.ActorStaff + ":" + staffID
	sids, err := r.rdb.SMembers(ctx, actKey).Result()
	if err != nil || len(sids) == 0 {
		return false
	}
	for _, sid := range sids {
		raw, err := r.rdb.Get(ctx, routeSessionPref+sid).Result()
		if err == nil && raw != "" {
			var rec routeRecord
			if json.Unmarshal([]byte(raw), &rec) == nil && rec.ActorType == port.ActorStaff && rec.ActorID == staffID {
				return true
			}
		}
		_ = r.rdb.SRem(ctx, actKey, sid).Err()
	}
	return false
}

// OnlineStaffIDs 返回当前所有在线坐席 ID 集合。
func (r *Registry) OnlineStaffIDs(ctx context.Context) []string {
	seen := make(map[string]struct{})
	r.actorMu.RLock()
	for staffID, set := range r.staffByActor {
		if len(set) > 0 {
			seen[staffID] = struct{}{}
		}
	}
	r.actorMu.RUnlock()

	if r.rdb != nil {
		prefix := routeActorPref + port.ActorStaff + ":"
		var cursor uint64
		for {
			keys, next, err := r.rdb.Scan(ctx, cursor, prefix+"*", 100).Result()
			if err != nil {
				break
			}
			for _, k := range keys {
				staffID := strings.TrimPrefix(k, prefix)
				if _, exists := seen[staffID]; !exists && r.IsStaffOnline(ctx, staffID) {
					seen[staffID] = struct{}{}
				}
			}
			cursor = next
			if cursor == 0 {
				break
			}
		}
	}

	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out
}

// CloseAll 优雅关闭全部当前连接（仅关闭套接字与本地索引，不逐条打 Redis 以加速进程退出）。
func (r *Registry) CloseAll() {
	var all []*Connection
	for i := 0; i < numRegistryShards; i++ {
		r.shards[i].mu.Lock()
		for _, c := range r.shards[i].conns {
			all = append(all, c)
		}
		r.shards[i].conns = make(map[string]*Connection)
		r.shards[i].mu.Unlock()
	}
	r.actorMu.Lock()
	r.byActor = make(map[string]map[string]*Connection)
	r.staffByActor = make(map[string]map[string]*Connection)
	r.actorMu.Unlock()

	for _, c := range all {
		c.closeLocalOnly()
	}
}

func includesCustomer(audience string) bool {
	return audience == AudienceCustomer ||
		audience == AudienceCustomerAssigned ||
		audience == AudienceCustomerAllStaff
}

func includesAssigned(audience string) bool {
	return audience == AudienceAssigned ||
		audience == AudienceCustomerAssigned ||
		audience == AudienceCustomerAllStaff
}
