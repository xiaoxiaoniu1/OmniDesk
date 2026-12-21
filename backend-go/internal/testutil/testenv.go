package testutil

import (
	"context"
	"net"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Env struct {
	DB        *gorm.DB
	MiniRedis *miniredis.Miniredis
	RDB       *redis.Client
}

// NewEnv 为每个测试创建独立的 SQLite 和 Redis，按依赖逆序释放。
func NewEnv(t *testing.T) *Env {
	t.Helper()

	// 同一测试的多条连接共享表结构，事务内的独立查询也能取得连接。
	dsn := "file:" + ids.NewID() + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatalf("get sqlite pool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatalf("migrate test schema: %v", err)
	}

	mr := miniredis.NewMiniRedis()
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{
		Dialer: func(context.Context, string, string) (net.Conn, error) { return mr.Dial() },
	})
	t.Cleanup(func() { _ = rdb.Close() })
	return &Env{DB: db, MiniRedis: mr, RDB: rdb}
}
