package auth

import (
	"context"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
)

const refreshDedupTTL = 3 * time.Second

// sessionStore 的前缀和过期策略在构造时确定，不能由请求选择。
// session -> userID|access，access -> userID|session，user-session -> session。
type sessionStore struct {
	rdb                   *redis.Client
	prefix                string
	sessionTTL, accessTTL time.Duration
}

func newSessionStore(rdb *redis.Client, prefix string, sessionSeconds, accessSeconds int) sessionStore {
	return sessionStore{
		rdb:        rdb,
		prefix:     prefix,
		sessionTTL: time.Duration(sessionSeconds) * time.Second,
		accessTTL:  time.Duration(min(accessSeconds, sessionSeconds)) * time.Second,
	}
}

type tokens struct {
	session, access string
	expiresAt       int64
}

// 在同一个 Redis 脚本中取出旧会话最新绑定的短令牌，避免刷新和吊销交错。
// 旧 Cookie 迟到时只删除自身，不能清除新登录的索引。
const removeSessionLua = `
local prefix = ARGV[1]
local function remove(session)
    if not session then return end
    local key = prefix .. 'session:' .. session
    local raw = redis.call('GET', key)
    if not raw then return end
    local uid, access = string.match(raw, '^([^|]+)|([^|]+)$')
    if not uid then return end
    redis.call('DEL', key, prefix .. 'session:refresh-recent:' .. session)
    local accessKey = prefix .. 'access:' .. access
    if redis.call('GET', accessKey) == uid .. '|' .. session then redis.call('DEL', accessKey) end
    local index = prefix .. 'user-session:' .. uid
    if redis.call('GET', index) == session then redis.call('DEL', index) end
end
`

var issueScript = redis.NewScript(removeSessionLua + `
local uid, session, access = ARGV[2], ARGV[3], ARGV[4]
remove(redis.call('GET', KEYS[1]))
redis.call('SET', KEYS[1], session, 'PX', ARGV[5])
redis.call('SET', KEYS[2], uid .. '|' .. access, 'PX', ARGV[5])
redis.call('SET', KEYS[3], uid .. '|' .. session, 'PX', ARGV[6])
return 1
`)

func (s sessionStore) issue(ctx context.Context, uid string) (tokens, error) {
	session, access := ids.NewToken(32), ids.NewToken(32)
	keys := []string{
		s.prefix + "user-session:" + uid,
		s.prefix + "session:" + session,
		s.prefix + "access:" + access,
	}
	err := issueScript.Run(ctx, s.rdb, keys, s.prefix, uid, session, access,
		s.sessionTTL.Milliseconds(), s.accessTTL.Milliseconds()).Err()
	if err != nil {
		return tokens{}, errcode.Internal("写入会话失败")
	}
	return tokens{session: session, access: access, expiresAt: time.Now().Add(s.accessTTL).UnixMilli()}, nil
}

var revokeScript = redis.NewScript(removeSessionLua + `
remove(ARGV[2] or redis.call('GET', KEYS[1]))
return 1
`)

func (s sessionStore) revokeUser(ctx context.Context, userID string) {
	if uid := strings.TrimSpace(userID); uid != "" {
		if err := revokeScript.Run(ctx, s.rdb, []string{s.prefix + "user-session:" + uid}, s.prefix).Err(); err != nil {
			logger.L().Warn("吊销用户会话失败", zap.String("userId", uid))
		}
	}
}

func (s sessionStore) logout(ctx context.Context, session, bearer string) {
	session, bearer = strings.TrimSpace(session), strings.TrimSpace(bearer)
	if session == "" && bearer != "" {
		raw, err := s.rdb.Get(ctx, s.prefix+"access:"+bearer).Result()
		if err != nil {
			return
		}
		_, session, _ = splitPair(raw)
	}
	if session != "" {
		if err := revokeScript.Run(ctx, s.rdb, nil, s.prefix, session).Err(); err != nil {
			logger.L().Warn("注销会话失败")
		}
	}
}

// 在数据库复核账号状态后，重新读取当前绑定。并发刷新优先复用仍有效的短令牌。
// KEEPTTL 保留登录时的绝对截止时间，短令牌与去重缓存都不得超过该时间。
var refreshScript = redis.NewScript(`
local uid, session, access = ARGV[1], ARGV[2], ARGV[3]
local ttl = redis.call('PTTL', KEYS[1])
if ttl <= 0 or redis.call('GET', KEYS[2]) ~= session then return nil end
local raw = redis.call('GET', KEYS[1])
local owner, old = string.match(raw, '^([^|]+)|([^|]+)$')
if owner ~= uid then return nil end
local oldKey = ARGV[4] .. old
local binding = uid .. '|' .. session
local previous = redis.call('GET', oldKey)
if previous and previous ~= binding then return nil end
if previous and redis.call('GET', KEYS[3]) == old then
    local remaining = redis.call('PTTL', oldKey)
    if remaining > 0 then return {old, math.min(ttl, remaining)} end
end
local lifetime = math.min(ttl, tonumber(ARGV[5]))
redis.call('SET', KEYS[4], binding, 'PX', lifetime)
redis.call('SET', KEYS[1], uid .. '|' .. access, 'KEEPTTL')
redis.call('SET', KEYS[3], access, 'PX', math.min(lifetime, tonumber(ARGV[6])))
redis.call('DEL', oldKey)
return {access, lifetime}
`)

func (s sessionStore) refresh(ctx context.Context, session string, enabled func(context.Context, string) bool) (tokens, bool) {
	session = strings.TrimSpace(session)
	if session == "" {
		return tokens{}, false
	}
	key := s.prefix + "session:" + session
	raw, err := s.rdb.Get(ctx, key).Result()
	uid, _, ok := splitPair(raw)
	if err != nil || !ok || !enabled(ctx, uid) {
		return tokens{}, false
	}
	access := ids.NewToken(32)
	keys := []string{
		key,
		s.prefix + "user-session:" + uid,
		s.prefix + "session:refresh-recent:" + session,
		s.prefix + "access:" + access,
	}
	result, err := refreshScript.Run(ctx, s.rdb, keys, uid, session, access,
		s.prefix+"access:", s.accessTTL.Milliseconds(), refreshDedupTTL.Milliseconds()).Slice()
	if err != nil || len(result) != 2 {
		return tokens{}, false
	}
	token, _ := result[0].(string)
	ms, _ := result[1].(int64)
	if token == "" || ms <= 0 {
		return tokens{}, false
	}
	return tokens{session: session, access: token, expiresAt: time.Now().UnixMilli() + ms}, true
}

var verifyScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] or redis.call('GET', KEYS[2]) ~= ARGV[2]
    or redis.call('GET', KEYS[3]) ~= ARGV[3] then return 0 end
return math.min(redis.call('PTTL', KEYS[1]), redis.call('PTTL', KEYS[2]))
`)

func (s sessionStore) verify(ctx context.Context, access string) (string, time.Duration, error) {
	access = strings.TrimSpace(access)
	if access == "" {
		return "", 0, errcode.Unauthorized("未登录或访问令牌缺失")
	}
	key := s.prefix + "access:" + access
	raw, err := s.rdb.Get(ctx, key).Result()
	if err != nil {
		return "", 0, errcode.Unauthorized("短令牌无效或已过期")
	}
	uid, session, ok := splitPair(raw)
	if !ok {
		return "", 0, errcode.Unauthorized("短令牌格式无效")
	}
	keys := []string{key, s.prefix + "session:" + session, s.prefix + "user-session:" + uid}
	ms, err := verifyScript.Run(ctx, s.rdb, keys, raw, uid+"|"+access, session).Int64()
	if err != nil || ms <= 0 {
		return "", 0, errcode.Unauthorized("短令牌与会话不匹配")
	}
	return uid, time.Duration(ms) * time.Millisecond, nil
}

func splitPair(raw string) (string, string, bool) {
	first, last, ok := strings.Cut(raw, "|")
	if !ok || first == "" || last == "" || strings.Contains(last, "|") {
		return "", "", false
	}
	return first, last, true
}
