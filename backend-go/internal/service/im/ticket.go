package im

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

const ticketRedisPrefix = "im:ticket:"

var ticketFormatRe = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// TicketService 签发并原子消费绑定当前访问令牌的一次性 WebSocket 握手票据（实现 ws.TicketConsumer）。
type TicketService struct {
	cfg      *config.Config
	rdb      *redis.Client
	verifier port.AuthVerifier
}

var _ ws.TicketConsumer = (*TicketService)(nil)

// NewTicketService 创建 WebSocket 一次性票据服务。
func NewTicketService(cfg *config.Config, rdb *redis.Client, verifier port.AuthVerifier) *TicketService {
	return &TicketService{
		cfg:      cfg,
		rdb:      rdb,
		verifier: verifier,
	}
}

// Issue 签发一次性连接票据并存入 Redis，日志绝不输出 ticket 与 accessToken。
func (s *TicketService) Issue(ctx context.Context, actorType, actorID, accessToken string) (*WsTicketDTO, error) {
	actorType = strings.TrimSpace(actorType)
	actorID = strings.TrimSpace(actorID)
	accessToken = strings.TrimSpace(accessToken)
	if actorType == "" || actorID == "" || accessToken == "" {
		return nil, errcode.Unauthorized("登录已失效")
	}
	if s.rdb == nil {
		return nil, errcode.Internal("缓存服务不可用")
	}

	// 1. 复核短令牌有效性（若注入了 AuthVerifier）
	if s.verifier != nil {
		switch actorType {
		case port.ActorCustomer:
			ident, err := s.verifier.VerifyCustomerAccessToken(ctx, accessToken)
			if err != nil || ident == nil || ident.UserID != actorID {
				return nil, errcode.Unauthorized("登录已失效")
			}
		case port.ActorStaff:
			ident, err := s.verifier.VerifyAdminAccessToken(ctx, accessToken)
			if err != nil || ident == nil || ident.UserID != actorID {
				return nil, errcode.Unauthorized("登录已失效")
			}
		default:
			return nil, errcode.Unauthorized("身份类型不合法")
		}
	}

	ticketTTLSec := 60
	if s.cfg != nil && s.cfg.IM.TicketTTLSeconds > 0 {
		ticketTTLSec = s.cfg.IM.TicketTTLSeconds
	}
	authTTLSec := 1800
	if s.cfg != nil {
		if actorType == port.ActorStaff && s.cfg.Auth.Admin.AccessTokenTTLSeconds > 0 {
			authTTLSec = s.cfg.Auth.Admin.AccessTokenTTLSeconds
		} else if actorType == port.ActorCustomer && s.cfg.Auth.Customer.AccessTokenTTLSeconds > 0 {
			authTTLSec = s.cfg.Auth.Customer.AccessTokenTTLSeconds
		}
	}

	nowMs := time.Now().UnixMilli()
	ticket := ids.NewID()
	stored := ws.ConsumedTicket{
		ActorType:       actorType,
		ActorID:         actorID,
		AuthRef:         accessToken,
		AuthExpiresAtMs: nowMs + int64(authTTLSec)*1000,
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return nil, errcode.Internal("签发票据失败")
	}

	ttl := time.Duration(ticketTTLSec) * time.Second
	if err := s.rdb.Set(ctx, ticketRedisPrefix+ticket, string(raw), ttl).Err(); err != nil {
		return nil, errcode.Internal("签发票据失败")
	}

	return &WsTicketDTO{
		Ticket:    ticket,
		ExpiresAt: nowMs + int64(ticketTTLSec)*1000,
		WSPath:    "/ws/im",
	}, nil
}

// ConsumeTicket 使用 GETDEL 原子取走并销毁票据，保证同一张票据最多被一个 WebSocket 连接消费一次。
func (s *TicketService) ConsumeTicket(ctx context.Context, ticket string) (*ws.ConsumedTicket, error) {
	ticket = strings.TrimSpace(ticket)
	if !ticketFormatRe.MatchString(ticket) || s.rdb == nil {
		return nil, errcode.Unauthorized("票据无效")
	}

	raw, err := s.rdb.GetDel(ctx, ticketRedisPrefix+ticket).Result()
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, errcode.Unauthorized("票据无效或已使用")
	}

	var consumed ws.ConsumedTicket
	if err := json.Unmarshal([]byte(raw), &consumed); err != nil {
		return nil, errcode.Unauthorized("票据无效")
	}
	if consumed.ActorType == "" || consumed.ActorID == "" || consumed.AuthRef == "" ||
		consumed.AuthExpiresAtMs <= time.Now().UnixMilli() {
		return nil, errcode.Unauthorized("票据对应的登录态已过期")
	}
	return &consumed, nil
}
