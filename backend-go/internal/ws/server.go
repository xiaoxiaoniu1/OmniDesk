package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
)

// Server 承载独立端口（默认 :8092）上的 IM WebSocket 网关。
type Server struct {
	cfg        *config.Config
	verifier   port.AuthVerifier
	tickets    TicketConsumer
	commands   CommandHandler
	registry   *Registry
	upgrader   websocket.Upgrader
	httpServer *http.Server
}

// NewServer 构造 IM WebSocket 网关实例。
func NewServer(
	cfg *config.Config,
	verifier port.AuthVerifier,
	tickets TicketConsumer,
	commands CommandHandler,
	registry *Registry,
) *Server {
	s := &Server{
		cfg:      cfg,
		verifier: verifier,
		tickets:  tickets,
		commands: commands,
		registry: registry,
	}
	s.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin: func(r *http.Request) bool {
			return s.originAllowed(r.Header.Get("Origin"))
		},
	}
	return s
}

// Handler 返回标准 http.Handler，供独立端口监听或 httptest.NewServer 集成测试直接挂载。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/im", s.handleWebSocket)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

// ListenAndServe 在配置的 WSPort（默认 8092）启动阻塞监听。
func (s *Server) ListenAndServe() error {
	wsPort := 8092
	if s.cfg != nil && s.cfg.Server.WSPort > 0 {
		wsPort = s.cfg.Server.WSPort
	}
	s.httpServer = &http.Server{
		Addr:              fmt.Sprintf(":%d", wsPort),
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	logger.L().Info("starting IM WebSocket gateway", zap.Int("port", wsPort))
	err := s.httpServer.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 优雅关闭全部在线连接与底层 HTTP 监听。
func (s *Server) Shutdown(ctx context.Context) error {
	if s.registry != nil {
		s.registry.CloseAll()
	}
	if s.httpServer != nil {
		return s.httpServer.Shutdown(ctx)
	}
	return nil
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// 1. 升级前严格校验请求方法、跨域来源与一次性票据；任何失败直接回 HTTP 状态码，绝不先升级再踢人
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusBadRequest, errcode.CodeIllegalParameter, "请求不正确")
		return
	}
	if !s.originAllowed(r.Header.Get("Origin")) {
		writeJSONError(w, http.StatusForbidden, errcode.CodeForbidden, "来源不被允许")
		return
	}

	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" || s.tickets == nil {
		writeJSONError(w, http.StatusUnauthorized, errcode.CodeUnauthorized, "请先登录")
		return
	}

	consumed, err := s.tickets.ConsumeTicket(r.Context(), ticket)
	if err != nil || consumed == nil {
		writeJSONError(w, http.StatusUnauthorized, errcode.CodeUnauthorized, "请先登录")
		return
	}

	// 2. 升级前复核短令牌对应登录态仍有效
	if !s.verifyConsumedTicket(r.Context(), consumed) {
		writeJSONError(w, http.StatusUnauthorized, errcode.CodeUnauthorized, "请先登录")
		return
	}

	// 3. 鉴权全部通过后升级为 WebSocket 连接并登记路由租约
	wsConn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.L().Info("ws upgrade failed", zap.Error(err))
		return
	}

	conn := newConnection(wsConn, consumed, s.cfg, s.registry, s.commands)
	if s.registry != nil {
		s.registry.Register(r.Context(), conn)
	}
	logger.L().Info("ws connection established",
		zap.String("actorType", conn.ActorType()),
		zap.String("actorId", conn.ActorID()),
	)
	conn.Serve()
}

func (s *Server) verifyConsumedTicket(ctx context.Context, consumed *ConsumedTicket) bool {
	if consumed.AuthExpiresAtMs <= time.Now().UnixMilli() {
		return false
	}
	if s.verifier == nil {
		return consumed.ActorType == port.ActorCustomer || consumed.ActorType == port.ActorStaff
	}
	switch consumed.ActorType {
	case port.ActorCustomer:
		ident, err := s.verifier.VerifyCustomerAccessToken(ctx, consumed.AuthRef)
		return err == nil && ident != nil && ident.UserID == consumed.ActorID
	case port.ActorStaff:
		ident, err := s.verifier.VerifyAdminAccessToken(ctx, consumed.AuthRef)
		return err == nil && ident != nil && ident.UserID == consumed.ActorID
	default:
		return false
	}
}

func (s *Server) originAllowed(origin string) bool {
	allowed := "*"
	if s.cfg != nil && strings.TrimSpace(s.cfg.Server.CrossOrigin) != "" {
		allowed = strings.TrimSpace(s.cfg.Server.CrossOrigin)
	}
	if allowed == "*" || origin == "" {
		return true
	}
	for _, item := range strings.Split(allowed, ",") {
		if strings.TrimSpace(item) == origin {
			return true
		}
	}
	return false
}

func writeJSONError(w http.ResponseWriter, httpStatus int, code, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": code,
		"msg":  msg,
	})
}
