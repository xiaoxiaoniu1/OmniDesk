package ws

import (
	"context"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

const (
	routeSessionPref = "im:route:session:"
	routeActorPref   = "im:route:actor:"
	gatewayNodeID    = "go-gateway"
)

type routeRecord struct {
	ActorType  string `json:"actor_type"`
	ActorID    string `json:"actor_id"`
	GatewayID  string `json:"gateway_id"`
	LeaseToken string `json:"lease_token"`
}

// KEYS 为会话字符串和身份集合，ARGV 为 sessionID、lease_token、路由 JSON 和 TTL。
// 旧连接不得续期或删除替代者，包括身份集合中的同名成员。
const checkRouteOwner = `
local raw = redis.call("GET", KEYS[1])
if raw then
    local ok, rec = pcall(cjson.decode, raw)
    if not ok or type(rec) ~= "table" or rec.lease_token ~= ARGV[2] then return 0 end
end
`

const putRoute = `
redis.call("SET", KEYS[1], ARGV[3], "PX", ARGV[4])
redis.call("SADD", KEYS[2], ARGV[1])
redis.call("PEXPIRE", KEYS[2], ARGV[4])
return 1
`

var (
	saveRouteScript    = redis.NewScript(putRoute)
	refreshRouteScript = redis.NewScript(checkRouteOwner + putRoute)
	deleteRouteScript  = redis.NewScript(checkRouteOwner + `
redis.call("DEL", KEYS[1])
return redis.call("SREM", KEYS[2], ARGV[1])
`)
	pruneMissingRoute = redis.NewScript(`
if redis.call("EXISTS", KEYS[1]) == 0 then
    return redis.call("SREM", KEYS[2], ARGV[1])
end
return 0
`)
)

func (c *Connection) routeKeys() []string {
	return []string{routeSessionPref + c.sessionID, routeActorPref + c.actorType + ":" + c.actorID}
}

func (r *Registry) SaveRoute(ctx context.Context, conn *Connection) {
	if conn == nil {
		return
	}
	conn.routeMu.Lock()
	defer conn.routeMu.Unlock()
	r.writeRoute(ctx, conn, false)
}

func (r *Registry) RefreshRoute(ctx context.Context, conn *Connection) {
	if conn == nil {
		return
	}
	conn.routeMu.Lock()
	defer conn.routeMu.Unlock()
	r.writeRoute(ctx, conn, true)
}

func (r *Registry) writeRoute(ctx context.Context, conn *Connection, refresh bool) {
	if r.rdb == nil || conn.closed.Load() || conn.unregistered {
		return
	}
	seconds := 90
	if r.cfg != nil && r.cfg.IM.SessionTTLSeconds > 0 {
		seconds = r.cfg.IM.SessionTTLSeconds
	}
	if conn.routeJSON == "" {
		raw, _ := json.Marshal(routeRecord{
			ActorType:  conn.actorType,
			ActorID:    conn.actorID,
			GatewayID:  gatewayNodeID,
			LeaseToken: conn.leaseToken,
		})
		conn.routeJSON = string(raw)
	}
	script := saveRouteScript
	if refresh {
		script = refreshRouteScript
	}
	ttl := time.Duration(seconds) * time.Second
	_ = script.Run(ctx, r.rdb, conn.routeKeys(), conn.sessionID, conn.leaseToken, conn.routeJSON, ttl.Milliseconds()).Err()
}

func (r *Registry) DeleteRoute(ctx context.Context, conn *Connection) {
	if conn == nil {
		return
	}
	conn.routeMu.Lock()
	defer conn.routeMu.Unlock()
	r.deleteRoute(ctx, conn)
}

func (r *Registry) deleteRoute(ctx context.Context, conn *Connection) {
	if r.rdb != nil {
		_ = deleteRouteScript.Run(ctx, r.rdb, conn.routeKeys(), conn.sessionID, conn.leaseToken).Err()
	}
}

func (r *Registry) hasStaffRoute(ctx context.Context, staffID string) bool {
	key := routeActorPref + port.ActorStaff + ":" + staffID
	sids, err := r.rdb.SMembers(ctx, key).Result()
	if err != nil || len(sids) == 0 {
		return false
	}
	keys := make([]string, len(sids))
	for i, sid := range sids {
		keys[i] = routeSessionPref + sid
	}
	values, err := r.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return false
	}
	for i, value := range values {
		if value == nil {
			_ = pruneMissingRoute.Run(ctx, r.rdb, []string{keys[i], key}, sids[i]).Err()
			continue
		}
		var rec routeRecord
		raw, _ := value.(string)
		if json.Unmarshal([]byte(raw), &rec) == nil && rec.ActorType == port.ActorStaff && rec.ActorID == staffID {
			return true
		}
	}
	return false
}
