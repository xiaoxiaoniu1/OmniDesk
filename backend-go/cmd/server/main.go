package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/app"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func main() {
	cfgPath := flag.String("config", "", "path to config.yaml")
	flag.Parse()

	defer func() { _ = logger.L().Sync() }()

	// 1. 加载配置（融合 config.yaml + .env + 系统环境变量）
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		logger.L().Fatal("failed to load config", zap.Error(err))
	}

	// 2. 初始化 MySQL 连接池（GORM）
	db, err := gorm.Open(mysql.Open(cfg.MySQL.DSN), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Warn),
	})
	if err != nil {
		logger.L().Fatal("failed to connect mysql", zap.Error(err))
	}
	sqlDB, err := db.DB()
	if err != nil {
		logger.L().Fatal("failed to unwrap sql.DB", zap.Error(err))
	}
	if cfg.MySQL.MaxOpenConns > 0 {
		sqlDB.SetMaxOpenConns(cfg.MySQL.MaxOpenConns)
	}
	if cfg.MySQL.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(cfg.MySQL.MaxIdleConns)
	}
	sqlDB.SetConnMaxLifetime(30 * time.Minute)

	// 3. 初始化 Redis 客户端
	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
		PoolSize: cfg.Redis.PoolSize,
	})
	defer func() { _ = rdb.Close() }()

	// 4. 组装并启动全栈应用
	application, err := app.New(cfg, db, rdb, nil)
	if err != nil {
		logger.L().Fatal("failed to assemble application", zap.Error(err))
	}
	ctx := context.Background()
	if err := application.Start(ctx); err != nil {
		logger.L().Fatal("failed to start application", zap.Error(err))
	}

	// 5. 监听系统退出信号并优雅停机
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	logger.L().Info("shutting down omnidesk-backend-go", zap.String("signal", sig.String()))

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	application.Shutdown(shutdownCtx)
	logger.L().Info("omnidesk-backend-go stopped cleanly")
}
