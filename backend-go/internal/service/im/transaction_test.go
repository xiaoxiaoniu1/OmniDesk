package im

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newTestIM(t *testing.T, rt port.RealtimePort) (*testutil.Env, *Bundle) {
	t.Helper()
	env := testutil.NewEnv(t)
	pool, err := env.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	return env, NewBundle(nil, env.DB, env.RDB, nil, nil, nil, nil, nil, rt, nil)
}

func openChat(t *testing.T, b *Bundle, customer string) *ConversationDTO {
	t.Helper()
	c, err := b.Chat.OpenForCustomer(t.Context(), customer)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func runTogether(n int, f func(int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			f(i)
		}()
	}
	close(start)
	wg.Wait()
}

type publisherFunc func(...string)

func (f publisherFunc) Notify(ids ...string) { f(ids...) }

func concurrentDB(t *testing.T) *gorm.DB {
	t.Helper()
	// SQLite 不支持 FOR UPDATE。用 IMMEDIATE 事务取得写锁，在多连接池上并发提交。
	dsn := filepath.Join(t.TempDir(), "im.db") + "?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	pool.SetMaxOpenConns(6)
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestConcurrentSendSequenceAndIdempotency(t *testing.T) {
	db := concurrentDB(t)
	b := NewBundle(nil, db, nil, nil, nil, nil, nil, nil, nil, nil)
	ctx := t.Context()
	const unique = 8
	var published atomic.Int64
	b.Chat.SetOutboxPublisher(publisherFunc(func(ids ...string) {
		var count int64
		if err := db.Model(&model.IMOutbox{}).Where("event_id IN ?", ids).Count(&count).Error; err != nil || count != int64(len(ids)) {
			t.Errorf("notified before commit, count=%d err=%v", count, err)
		}
		published.Add(count)
	}))
	runTogether(unique*3, func(i int) {
		c, err := b.Chat.OpenForCustomer(ctx, "customer")
		if err != nil {
			t.Error(err)
			return
		}
		_, err = b.Chat.SendMessage(ctx, port.ActorCustomer, "customer", c.ConversationID, fmt.Sprintf("client_%d", i%unique), "消息", nil)
		if err != nil {
			t.Error(err)
		}
	})
	c := openChat(t, b, "customer")
	var rows []model.IMMessage
	if err := db.Order("seq").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != unique+1 || c.LastSeq != unique+1 || published.Load() != 1+2*unique {
		t.Fatalf("rows=%d last=%d events=%d", len(rows), c.LastSeq, published.Load())
	}
	seen := map[string]bool{}
	for i, row := range rows {
		if row.Seq != int64(i+1) || row.SessionID != c.SessionID || row.SourceGenerationID != nil {
			t.Fatalf("invalid row %d", i)
		}
		if i == 0 {
			if row.ClientMsgID != nil || row.MessageType != MsgTypeWelcome {
				t.Fatal("invalid welcome")
			}
			continue
		}
		if row.ClientMsgID == nil || *row.ClientMsgID == "" || seen[*row.ClientMsgID] {
			t.Fatal("invalid or repeated client key")
		}
		seen[*row.ClientMsgID] = true
	}
}

func TestOutboxFailureRollsBackMessageAndBinding(t *testing.T) {
	env, b := newTestIM(t, nil)
	ctx := t.Context()
	c := openChat(t, b, "buyer")
	grant, err := b.Attachment.Initiate(ctx, "buyer", c.ConversationID, "image.png", "image/png", 42)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Attachment.Complete(ctx, "buyer", grant.ID); err != nil {
		t.Fatal(err)
	}
	var notified int
	b.Chat.SetOutboxPublisher(publisherFunc(func(ids ...string) { notified += len(ids) }))
	failure := errors.New("outbox unavailable")
	fail := true
	if err := env.DB.Callback().Create().Before("gorm:create").Register("test:fail_ai_request", func(db *gorm.DB) {
		if ev, ok := db.Statement.Dest.(*model.IMOutbox); ok && fail && ev.EventType == ws.EventAIReplyRequested {
			db.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	send := func() (*ws.MessageWire, error) {
		return b.Chat.SendMessage(ctx, port.ActorCustomer, "buyer", c.ConversationID, "image_req", "", []string{grant.ID})
	}
	if _, err := send(); !errors.Is(err, failure) {
		t.Fatalf("send error=%v", err)
	}
	var count int64
	if err := env.DB.Model(&model.IMOutbox{}).Count(&count).Error; err != nil || count != 1 || notified != 0 {
		t.Fatalf("outbox=%d notified=%d err=%v", count, notified, err)
	}
	var session model.IMSession
	if err := env.DB.First(&session).Error; err != nil || session.CurrentGenerationID != nil {
		t.Fatalf("generation leaked: %v", err)
	}
	fail = false
	msg, err := send()
	if err != nil || msg.Seq != c.LastSeq+1 || notified != 2 {
		t.Fatalf("retry failed, notifications=%d err=%v", notified, err)
	}
}

func TestRetryDoesNotStartSessionOrBypassAuthorization(t *testing.T) {
	env, b := newTestIM(t, nil)
	ctx := t.Context()
	c := openChat(t, b, "buyer")
	send := func(actor string) (*ws.MessageWire, error) {
		return b.Chat.SendMessage(ctx, actor, "buyer", c.ConversationID, "client_msg", "same", nil)
	}
	m, err := send(SenderCustomer)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.DB.Model(&model.IMSession{}).Where("session_id = ?", c.SessionID).Update("expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	again, err := send(SenderCustomer)
	if err != nil || again.MessageID != m.MessageID {
		t.Fatalf("failed replay: %v", err)
	}
	var count int64
	if err := env.DB.Model(&model.IMSession{}).Count(&count).Error; err != nil || count != 1 {
		t.Errorf("replay created another session, count=%d err=%v", count, err)
	}
	var biz *errcode.BizError
	if _, err := send("UNKNOWN"); !errors.As(err, &biz) || biz.Code != errcode.CodeForbidden {
		t.Errorf("invalid actor replay: %v", err)
	}
}

type dbConfig struct{ db *gorm.DB }

func (d dbConfig) GetWelcomeMessage(context.Context) string { return "welcome" }
func (d dbConfig) GetDialogTTLHours(ctx context.Context) (int, int) {
	var n int64
	if d.db.WithContext(ctx).Model(&model.IMConversation{}).Count(&n).Error != nil {
		return 0, 0
	}
	return 2, 3
}

func TestConfigReadOutsideTransaction(t *testing.T) {
	env, b := newTestIM(t, nil)
	b.Chat.SetSysConfigReader(dbConfig{env.DB})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c, err := b.Chat.OpenForCustomer(ctx, "buyer")
	if err != nil {
		t.Fatal(err)
	}
	if c.SessionExpiresAt-time.Now().UnixMilli() < int64(119*time.Minute/time.Millisecond) || c.SessionExpiresAt > time.Now().Add(2*time.Hour).UnixMilli() {
		t.Fatal("wrong agent TTL")
	}
	if _, err := b.Handoff.CustomerTransfer(ctx, "buyer", c.ConversationID); err != nil {
		t.Fatal(err)
	}
}
