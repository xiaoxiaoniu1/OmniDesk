package app

import (
	"context"
	"fmt"
	"net"
	"net/http"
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

// Application 聚合 Go 后端全部核心组件、HTTP/WebSocket/gRPC 三大监听端点与后台守护协程。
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

	httpSrv  *http.Server
	grpcLis  net.Listener
	bgCancel context.CancelFunc
	stopOnce sync.Once
}

// New 组装全套业务模块、注册 Gin 全部 HTTP 路由并装配内部 gRPC 与 WebSocket 网关。
// 若 aiOverride 不为空则优先注入（便于单元测试或未来路线 B 替换为原生 Go Eino 实现）。
func New(cfg *config.Config, db *gorm.DB, rdb *redis.Client, aiOverride port.AiEnginePort) (*Application, error) {
	// 1. 初始化对象存储签名器与 AI 引擎端口（路线 A 默认走 Python gRPC；路线 B 仅需替换此处注入）
	kodoSigner := kodo.NewSigner(cfg.Kodo)
	var (
		aiEngine port.AiEnginePort = aiOverride
		pyCli    *pygrpc.Client
		err      error
	)
	if aiEngine == nil {
		pyCli, err = pygrpc.NewClient(cfg.AIEngine)
		if err != nil {
			return nil, fmt.Errorf("init python ai engine grpc client: %w", err)
		}
		aiEngine = pyCli
	}

	// 2. 初始化基础业务服务（鉴权、欢迎语/会话时长配置、System Prompt、Bleve FAQ、评测记录）
	authSvc := authsvc.NewService(db, rdb, cfg.Auth)
	sysCfgSvc := sysconfigsvc.NewService(db)
	promptSvc := promptsvc.NewService(db)
	faqSvc := faqsvc.NewService(db, rdb, cfg.FAQ, cfg.AIEngine.RagModelsURL)
	evalSvc := evalsvc.NewService(db, rdb, cfg.Eval, faqSvc, aiEngine, promptSvc)

	// 3. 初始化 WebSocket 在线注册表、Transactional Outbox + Kafka 总线及 IM 全家桶
	wsRegistry := ws.NewRegistry(cfg, rdb, authSvc)
	bus := eventbus.NewBus(cfg, db, rdb, kodoSigner, wsRegistry, faqSvc, aiEngine, promptSvc, evalSvc)
	imBundle := imsvc.NewBundle(cfg, db, rdb, kodoSigner, authSvc, sysCfgSvc, faqSvc, bus, wsRegistry, evalSvc)
	bus.SetHandoffPort(imBundle.Handoff)
	wsServer := ws.NewServer(cfg, authSvc, imBundle.Tickets, imBundle.Chat, wsRegistry)

	// 4. 初始化工单 8 场景状态机、Agent 副作用 WAL/自动补偿、知识库管理及内部工具 gRPC 服务
	ticketSvc := ticketsvc.NewService(db, cfg.Ticket, kodoSigner)
	agentGovSvc := agentgovsvc.NewService(db, ticketSvc)
	var knowledgeOpts []knowledgesvc.Option
	if rdb != nil {
		knowledgeOpts = append(knowledgeOpts, knowledgesvc.WithRedisLock(redislock.New(rdb)))
	}
	knowledgeSvc := knowledgesvc.NewService(aiEngine, knowledgeOpts...)
	toolServer := grpcserver.NewToolServer(ticketSvc, agentGovSvc, imBundle.Handoff)
	grpcSrv := grpcserver.NewGRPCServer(toolServer)

	// 5. 汇聚全部领域的内置定时任务处理器并注入动态 Cron 调度中心
	var cronHandlers []port.ScheduleHandler
	cronHandlers = append(cronHandlers, imBundle.Maintenance...)
	cronHandlers = append(cronHandlers, faqSvc.ScheduleHandlers()...)
	cronHandlers = append(cronHandlers, agentGovSvc.ScheduleHandlers()...)
	cronHandlers = append(cronHandlers, evalSvc.ScheduleHandlers()...)
	scheduleSvc := schedulesvc.NewService(db, cronHandlers...)

	// 6. 构建 Gin HTTP 路由树（100% 兼容前端 /api/login/**, /api/client/**, /api/admin/**）
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(middleware.TraceAndRecovery(), middleware.CORS(cfg.Server.CrossOrigin))
	router.GET("/healthz", func(c *gin.Context) {
		response.OK(c, gin.H{
			"status":  "UP",
			"service": "omnidesk-backend-go",
			"version": cfg.Server.APIVersion,
		})
	})

	authhandler.NewHandler(authSvc).RegisterRoutes(router)
	sysconfighandler.NewHandler(sysCfgSvc).RegisterRoutes(router, authSvc)
	prompthandler.NewHandler(promptSvc).RegisterRoutes(router, authSvc)
	schedulehandler.NewHandler(scheduleSvc).RegisterRoutes(router, authSvc)
	imhandler.NewHandlerFromBundle(authSvc, imBundle).RegisterRoutes(router)
	faqhandler.NewHandler(faqSvc).RegisterRoutes(router, authSvc)
	tickethandler.NewHandler(ticketSvc).RegisterRoutes(router, authSvc)
	agenthandler.NewHandler(agentGovSvc).RegisterRoutes(router, authSvc)
	knowledgehandler.NewHandler(knowledgeSvc).RegisterRoutes(router, authSvc)
	evalhandler.NewHandler(evalSvc).RegisterRoutes(router, authSvc)

	return &Application{
		Cfg:         cfg,
		DB:          db,
		RDB:         rdb,
		Router:      router,
		WSServer:    wsServer,
		GRPCSrv:     grpcSrv,
		aiClient:    pyCli,
		faqSvc:      faqSvc,
		evalSvc:     evalSvc,
		bus:         bus,
		imBundle:    imBundle,
		scheduleSvc: scheduleSvc,
	}, nil
}

// Start 启动后台 FAQ 索引预热、Cron 种子任务与调度器、坐席排队分配、Outbox+Kafka 总线及三大网络监听端口。
func (a *Application) Start(ctx context.Context) error {
	bgCtx, cancel := context.WithCancel(ctx)
	a.bgCancel = cancel

	// 1. 预热 Bleve FAQ 内存快照与内置 Cron 任务种子（首次失败不阻断进程启动，后续定时自愈）
	if err := a.faqSvc.RefreshIndexIfChanged(bgCtx, true); err != nil {
		logger.L().Warn("initial faq index warmup skipped", zap.Error(err))
	}
	if err := a.scheduleSvc.SeedBuiltInTasksIfEmpty(bgCtx); err != nil {
		logger.L().Warn("seed built-in schedule tasks skipped", zap.Error(err))
	}

	// 2. 启动后台守护 Worker
	a.bus.Start(bgCtx)
	a.imBundle.Assign.Start(bgCtx)
	a.scheduleSvc.Start(bgCtx)

	// 3. 启动内部 BusinessTool gRPC Server (:50052) 供 Python Agent 回调
	grpcAddr := fmt.Sprintf(":%d", a.Cfg.Server.GRPCToolPort)
	lis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		cancel()
		return fmt.Errorf("listen grpc tool server %s: %w", grpcAddr, err)
	}
	a.grpcLis = lis
	go func() {
		logger.L().Info("internal BusinessTool gRPC server listening", zap.String("addr", grpcAddr))
		if serveErr := a.GRPCSrv.Serve(lis); serveErr != nil {
			logger.L().Warn("grpc tool server exited", zap.Error(serveErr))
		}
	}()

	// 4. 启动独立 WebSocket 实时长连接网关 (:8092)
	go func() {
		logger.L().Info("IM WebSocket gateway listening", zap.Int("port", a.Cfg.Server.WSPort))
		if wsErr := a.WSServer.ListenAndServe(); wsErr != nil && wsErr != http.ErrServerClosed {
			logger.L().Error("websocket gateway error", zap.Error(wsErr))
		}
	}()

	// 5. 启动 Gin HTTP REST 服务 (:8091)
	httpAddr := fmt.Sprintf(":%d", a.Cfg.Server.HTTPPort)
	a.httpSrv = &http.Server{
		Addr:              httpAddr,
		Handler:           a.Router,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		logger.L().Info("HTTP API server listening", zap.String("addr", httpAddr))
		if httpErr := a.httpSrv.ListenAndServe(); httpErr != nil && httpErr != http.ErrServerClosed {
			logger.L().Error("http server error", zap.Error(httpErr))
		}
	}()

	return nil
}

// Shutdown 按序优雅关闭网络入口、后台 Worker 与外部连接。
func (a *Application) Shutdown(ctx context.Context) {
	a.stopOnce.Do(func() {
		if a.httpSrv != nil {
			_ = a.httpSrv.Shutdown(ctx)
		}
		if a.WSServer != nil {
			_ = a.WSServer.Shutdown(ctx)
		}
		if a.GRPCSrv != nil {
			a.GRPCSrv.GracefulStop()
		}
		if a.bgCancel != nil {
			a.bgCancel()
		}
		if a.imBundle != nil && a.imBundle.Assign != nil {
			a.imBundle.Assign.Stop()
		}
		if a.bus != nil {
			_ = a.bus.Close()
		}
		if a.evalSvc != nil {
			a.evalSvc.Close()
		}
		if a.faqSvc != nil {
			a.faqSvc.Close()
		}
		if a.aiClient != nil {
			_ = a.aiClient.Close()
		}
	})
}
