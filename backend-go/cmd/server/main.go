package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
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
	path := flag.String("config", "", "path to config.yaml")
	flag.Parse()
	if err := run(*path); err != nil {
		logger.L().Error("omnidesk-backend-go stopped", zap.Error(err))
		_ = logger.L().Sync()
		os.Exit(1)
	}
	logger.L().Info("omnidesk-backend-go stopped")
	_ = logger.L().Sync()
}

func run(path string) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}

	pool, err := sql.Open(mysql.DefaultDriverName, cfg.MySQL.DSN)
	if err != nil {
		return fmt.Errorf("open mysql: %w", err)
	}
	defer func() { err = errors.Join(err, pool.Close()) }()
	db, err := connectMySQL(ctx, pool, cfg.MySQL)
	if err != nil {
		return fmt.Errorf("connect mysql: %w", err)
	}

	rdb := redis.NewClient(&redis.Options{
		Addr:                  cfg.Redis.Addr,
		Password:              cfg.Redis.Password,
		DB:                    cfg.Redis.DB,
		PoolSize:              cfg.Redis.PoolSize,
		ContextTimeoutEnabled: true,
	})
	defer func() { err = errors.Join(err, rdb.Close()) }()

	application, err := app.New(cfg, db, rdb, nil)
	if err != nil {
		return fmt.Errorf("assemble application: %w", err)
	}
	// 构造服务时已经分配后台资源，启动失败也要先关应用再关连接池。
	defer func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		application.Shutdown(shutdown)
		err = errors.Join(err, shutdown.Err())
	}()
	if err := application.Start(ctx); err != nil {
		return fmt.Errorf("start application: %w", err)
	}
	<-ctx.Done()
	stop()
	logger.L().Info("shutting down omnidesk-backend-go")
	return nil
}

func connectMySQL(ctx context.Context, pool *sql.DB, cfg config.MySQLConfig) (*gorm.DB, error) {
	if cfg.MaxOpenConns > 0 {
		pool.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		pool.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	pool.SetConnMaxLifetime(30 * time.Minute)
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.PingContext(probe); err != nil {
		return nil, err
	}

	sqlLog := gormlogger.New(zap.NewStdLog(logger.L()), gormlogger.Config{
		LogLevel:             gormlogger.Warn,
		SlowThreshold:        200 * time.Millisecond,
		ParameterizedQueries: true,
	})
	return gorm.Open(mysql.New(mysql.Config{Conn: pool, DSN: cfg.DSN}), &gorm.Config{
		Logger:               sqlLog,
		DisableAutomaticPing: true,
	})
}
