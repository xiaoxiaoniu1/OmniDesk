package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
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
	// http.Server 不等待已升级的连接，单独跟踪处理协程直至两个泵都已退出。
	lifecycleMu sync.Mutex
	active      int
	drained     chan struct{}
}

// NewServer 构造 IM WebSocket 网关实例。
func NewServer(
	cfg *config.Config,
	verifier port.AuthVerifier,
	tickets TicketConsumer,
	commands CommandHandler,
	registry *Registry,
) *Server {
	if registry == nil {
		registry = NewRegistry(cfg, nil, verifier)
	}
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
	wsPort := 8092
	if cfg != nil && cfg.Server.WSPort > 0 {
		wsPort = cfg.Server.WSPort
	}
	s.httpServer = &http.Server{
		Addr:              fmt.Sprintf(":%d", wsPort),
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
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
	logger.L().Info("starting IM WebSocket gateway", zap.String("addr", s.httpServer.Addr))
	err := s.httpServer.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 优雅关闭全部在线连接与底层 HTTP 监听。
func (s *Server) Shutdown(ctx context.Context) error {
	s.lifecycleMu.Lock()
	if s.drained == nil {
		s.drained = make(chan struct{})
		if s.active == 0 {
			close(s.drained)
		}
	}
	drained := s.drained
	s.lifecycleMu.Unlock()

	s.registry.CloseAll()
	if err := s.httpServer.Shutdown(ctx); err != nil {
		return err
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) beginHandler() bool {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.drained != nil {
		return false
	}
	s.active++
	return true
}

func (s *Server) endHandler() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.active--
	if s.drained != nil && s.active == 0 {
		close(s.drained)
	}
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if !s.beginHandler() {
		writeJSONError(w, http.StatusServiceUnavailable, errcode.CodeUnError, "服务未就绪")
		return
	}
	defer s.endHandler()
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
	if err != nil || consumed == nil || !s.verifyConsumedTicket(r.Context(), consumed) {
		writeJSONError(w, http.StatusUnauthorized, errcode.CodeUnauthorized, "请先登录")
		return
	}

	conn := newConnection(nil, consumed, s.cfg, s.registry, s.commands)
	s.registry.Register(r.Context(), conn)

	// 票据由 TicketConsumer 原子核销并预先完成在线路由登记，确保客户端收到 101 后立即可达；升级失败则立即回滚注销。
	wsConn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		conn.Close()
		logger.L().Info("ws upgrade failed", zap.Error(err))
		return
	}
	if !conn.attachSocket(wsConn) {
		return
	}
	// 处理 Upgrade 与 CloseAll 交错时刚完成升级的连接。
	s.lifecycleMu.Lock()
	stopping := s.drained != nil
	s.lifecycleMu.Unlock()
	if stopping {
		conn.Close()
		return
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
	return verifyIdentity(ctx, s.verifier, consumed.ActorType, consumed.ActorID, consumed.AuthRef)
}

func verifyIdentity(ctx context.Context, verifier port.AuthVerifier, role, id, ref string) bool {
	if verifier == nil {
		return role == port.ActorCustomer || role == port.ActorStaff
	}
	switch role {
	case port.ActorCustomer:
		ident, err := verifier.VerifyCustomerAccessToken(ctx, ref)
		return err == nil && ident != nil && ident.UserID == id
	case port.ActorStaff:
		ident, err := verifier.VerifyAdminAccessToken(ctx, ref)
		return err == nil && ident != nil && ident.UserID == id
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
