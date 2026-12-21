package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/adapter/pygrpc"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/eventbus"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/grpcserver"
	agenthandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/agent"
	authhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/auth"
	evalhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/eval"
	faqhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/faq"
	imhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/im"
	knowledgehandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/knowledge"
	prompthandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/prompt"
	schedulehandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/schedule"
	sysconfighandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/sysconfig"
	tickethandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	agentgovsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/agentgov"
	authsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/auth"
	evalsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/eval"
	faqsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/faq"
	imsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	knowledgesvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/knowledge"
	promptsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/prompt"
	schedulesvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/schedule"
	sysconfigsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/sysconfig"
	ticketsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"
)

// Application 持有服务和监听器。注入的数据库、Redis 与 AI 实现由调用方关闭。
type Application struct {
	Cfg      *config.Config
	DB       *gorm.DB
	RDB      *redis.Client
	Router   *gin.Engine
	WSServer *ws.Server
	GRPCSrv  *grpc.Server

	aiClient    *pygrpc.Client
	faqSvc      *faqsvc.Service
	evalSvc     *evalsvc.Service
	bus         *eventbus.Bus
	imBundle    *imsvc.Bundle
	scheduleSvc *schedulesvc.Service

	mu       sync.Mutex
	stopped  bool
	bgCancel context.CancelFunc
	httpSrv  *http.Server
	wsHTTP   *http.Server
	serving  sync.WaitGroup
}

func New(cfg *config.Config, db *gorm.DB, rdb *redis.Client, aiOverride port.AiEnginePort) (*Application, error) {
	if cfg == nil {
		return nil, errors.New("app: missing configuration")
	}
	a := &Application{Cfg: cfg, DB: db, RDB: rdb}
	ai := aiOverride
	if ai == nil {
		client, err := pygrpc.NewClient(cfg.AIEngine)
		if err != nil {
			return nil, fmt.Errorf("initialize ai engine: %w", err)
		}
		a.aiClient = client
		ai = client
	}

	signer := kodo.NewSigner(cfg.Kodo)
	auth := authsvc.NewService(db, rdb, cfg.Auth)
	sys := sysconfigsvc.NewService(db)
	prompts := promptsvc.NewService(db)
	a.faqSvc = faqsvc.NewService(db, rdb, cfg.FAQ, cfg.AIEngine.RagModelsURL)
	a.evalSvc = evalsvc.NewService(db, rdb, cfg.Eval, a.faqSvc, ai, prompts)

	registry := ws.NewRegistry(cfg, rdb, auth)
	a.bus = eventbus.NewBus(cfg, db, rdb, signer, registry, a.faqSvc, ai, prompts, a.evalSvc)
	im := imsvc.NewBundle(cfg, db, rdb, signer, auth, sys, a.faqSvc, a.bus, registry, a.evalSvc)
	a.imBundle = im
	a.bus.SetHandoffPort(im.Handoff)
	a.WSServer = ws.NewServer(cfg, auth, im.Tickets, im.Chat, registry)

	tickets := ticketsvc.NewService(db, cfg.Ticket, signer)
	gov := agentgovsvc.NewService(db, tickets)
	a.GRPCSrv = grpcserver.NewGRPCServer(grpcserver.NewToolServer(tickets, gov, im.Handoff))
	knowledge := newKnowledgeService(ai, rdb)
	tasks := slices.Concat(im.Maintenance, a.faqSvc.ScheduleHandlers(), gov.ScheduleHandlers(), a.evalSvc.ScheduleHandlers())
	a.scheduleSvc = schedulesvc.NewService(db, tasks...)

	r := newRouter(cfg.Server)
	authhandler.NewHandler(auth).RegisterRoutes(r)
	sysconfighandler.NewHandler(sys).RegisterRoutes(r, auth)
	prompthandler.NewHandler(prompts).RegisterRoutes(r, auth)
	schedulehandler.NewHandler(a.scheduleSvc).RegisterRoutes(r, auth)
	imhandler.NewHandlerFromBundle(auth, im).RegisterRoutes(r)
	faqhandler.NewHandler(a.faqSvc).RegisterRoutes(r, auth)
	tickethandler.NewHandler(tickets).RegisterRoutes(r, auth)
	agenthandler.NewHandler(gov).RegisterRoutes(r, auth)
	knowledgehandler.NewHandler(knowledge).RegisterRoutes(r, auth)
	evalhandler.NewHandler(a.evalSvc).RegisterRoutes(r, auth)
	a.Router = r
	return a, nil
}

func newKnowledgeService(ai port.AiEnginePort, rdb *redis.Client) *knowledgesvc.Service {
	if rdb == nil {
		return knowledgesvc.NewService(ai)
	}
	return knowledgesvc.NewService(ai, knowledgesvc.WithRedisLock(redislock.New(rdb)))
}

func newRouter(cfg config.ServerConfig) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(middleware.TraceAndRecovery(), middleware.CORS(cfg.CrossOrigin))
	r.GET("/healthz", func(c *gin.Context) {
		response.OK(c, gin.H{"status": "UP", "service": "omnidesk-backend-go", "version": cfg.APIVersion})
	})
	return r
}

// Start 先绑定全部端口，再启动后台任务和请求处理。启动失败时允许重试。
func (a *Application) Start(ctx context.Context) error {
	var lc net.ListenConfig
	return a.start(ctx, lc.Listen)
}

func (a *Application) start(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return errors.New("app: already shut down")
	}
	if a.bgCancel != nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.Cfg == nil || a.DB == nil || a.bus == nil || a.WSServer == nil || a.GRPCSrv == nil {
		return errors.New("app: incomplete dependencies")
	}

	cfg := a.Cfg.Server
	if cfg.WSPort <= 0 {
		cfg.WSPort = 8092
	}
	httpSrv := &http.Server{Handler: a.Router, ReadHeaderTimeout: 10 * time.Second}
	// 复用网关的握手和连接管理逻辑，由应用统一管理两个 HTTP 监听器。
	wsHTTP := &http.Server{Handler: a.WSServer.Handler(), ReadHeaderTimeout: 10 * time.Second}
	endpoints := []struct {
		name  string
		port  int
		serve func(net.Listener) error
	}{
		{"grpc", cfg.GRPCToolPort, a.GRPCSrv.Serve},
		{"websocket", cfg.WSPort, wsHTTP.Serve},
		{"http", cfg.HTTPPort, httpSrv.Serve},
	}
	listeners := make([]net.Listener, 0, len(endpoints))
	defer func() {
		if a.bgCancel == nil {
			for _, lis := range listeners {
				_ = lis.Close()
			}
		}
	}()
	for _, ep := range endpoints {
		addr := fmt.Sprintf(":%d", ep.port)
		lis, err := listen(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("listen %s %s: %w", ep.name, addr, err)
		}
		listeners = append(listeners, lis)
	}
	a.warmUp(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	bg, cancel := context.WithCancel(ctx)
	a.bgCancel = cancel
	a.httpSrv, a.wsHTTP = httpSrv, wsHTTP
	a.bus.Start(bg)
	a.imBundle.Assign.Start(bg)
	a.scheduleSvc.Start(bg)
	for i, ep := range endpoints {
		a.serving.Add(1)
		go a.serve(ep.name, listeners[i], ep.serve)
	}
	return nil
}

func (a *Application) serve(name string, lis net.Listener, serve func(net.Listener) error) {
	defer a.serving.Done()
	log := logger.L().With(zap.String("server", name), zap.String("addr", lis.Addr().String()))
	log.Info("listening")
	if err := serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, grpc.ErrServerStopped) {
		log.Error("server exited", zap.Error(err))
	}
}

func (a *Application) warmUp(ctx context.Context) {
	// 构造时已加载的快照可直接复用，启动期间只检查版本变化。
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.faqSvc.RefreshIndexIfChanged(ctx, false); err != nil {
		logger.L().Warn("initial faq index warmup skipped", zap.Error(err))
	}
	if ctx.Err() != nil {
		return
	}
	if err := a.scheduleSvc.SeedBuiltInTasksIfEmpty(ctx); err != nil {
		logger.L().Warn("seed built-in schedule tasks skipped", zap.Error(err))
	}
}

// Shutdown 先停止入口，再停止生产任务，最后关闭下游服务。
func (a *Application) Shutdown(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return
	}
	a.stopped = true

	var draining sync.WaitGroup
	for _, server := range []*http.Server{a.httpSrv, a.wsHTTP} {
		if server == nil {
			continue
		}
		draining.Add(1)
		go func() {
			defer draining.Done()
			if err := server.Shutdown(ctx); err != nil {
				logger.L().Warn("http shutdown", zap.Error(errors.Join(err, server.Close())))
			}
		}()
	}
	draining.Wait()
	if a.WSServer != nil {
		if err := a.WSServer.Shutdown(ctx); err != nil {
			logger.L().Warn("websocket shutdown", zap.Error(err))
		}
	}
	if a.GRPCSrv != nil {
		stopGRPC(ctx, a.GRPCSrv)
	}
	a.serving.Wait()

	if a.bgCancel != nil {
		a.bgCancel()
	}
	if a.imBundle != nil && a.imBundle.Assign != nil {
		a.imBundle.Assign.Stop()
	}
	if a.bus != nil {
		a.bus.Stop()
	}
	if a.evalSvc != nil {
		a.evalSvc.Close()
	}
	if a.faqSvc != nil {
		if err := a.faqSvc.Close(); err != nil {
			logger.L().Warn("close faq", zap.Error(err))
		}
	}
	if err := a.aiClient.Close(); err != nil {
		logger.L().Warn("close ai engine", zap.Error(err))
	}
}

func stopGRPC(ctx context.Context, srv *grpc.Server) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.GracefulStop()
	}()
	select {
	case <-done:
	case <-ctx.Done():
		srv.Stop()
	}
}
