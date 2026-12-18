package testutil

import (
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Env struct {
	DB        *gorm.DB
	MiniRedis *miniredis.Miniredis
	RDB       *redis.Client
}

// NewEnv 为单元测试创建独立的内存 SQLite（自动建好全部 31 张表）与内存 Redis。
func NewEnv(t *testing.T) *Env {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatalf("automigrate models: %v", err)
	}

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{
		Addr: mr.Addr(),
	})
	t.Cleanup(func() {
		_ = rdb.Close()
	})

	return &Env{
		DB:        db,
		MiniRedis: mr,
		RDB:       rdb,
	}
}
