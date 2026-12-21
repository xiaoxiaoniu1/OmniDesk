package faq

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestCacheSingleflightIsolationAndVersion(t *testing.T) {
	ctx := t.Context()
	env := testutil.NewEnv(t)
	cfg := config.FAQConfig{Enabled: true, HitCacheEnabled: true, NegativeCacheEnabled: true,
		HitCacheTTLSeconds: 120, NegativeCacheTTLSeconds: 17, HighScore: 10000, LowScore: 0.01}
	s := NewService(env.DB, env.RDB, cfg, "")
	defer s.Close()
	req := AdminFAQSaveRequest{Product: "日历", Question: "如何共享公共日历给同事", AnswerShort: "共享设置"}
	item, err := s.AdminSave(ctx, req, "admin")
	if err != nil {
		t.Fatal(err)
	}
	v := s.Version()
	// 同时请求冷键，只应有一条 MGET 和一条 SET。
	before := env.MiniRedis.CommandCount()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			d, err := s.MatchQuestion(ctx, "", "", req.Question, req.Product)
			if err != nil || !d.DirectHit || d.MatchedFAQ.AnswerShort != req.AnswerShort {
				t.Errorf("direct hit: %+v %v", d, err)
				return
			}
			d.MatchedFAQ.AnswerShort = "mutated"
		}()
	}
	close(start)
	wg.Wait()
	if n := env.MiniRedis.CommandCount() - before; n != 2 {
		t.Fatalf("Redis command count=%d", n)
	}
	hit := fmt.Sprintf("faq:hit:%d:%s", v, faqengine.SHA256Hex(req.Product+"|"+faqengine.Normalize(req.Question)))
	if val, _ := env.MiniRedis.Get(hit); val != item.FAQID || env.MiniRedis.TTL(hit) != 120*time.Second {
		t.Fatal("Redis positive key or TTL")
	}
	s.l1.Purge()
	d, err := s.MatchQuestion(ctx, "", "", req.Question, req.Product)
	if err != nil || d.MatchType != "CACHE" || d.MatchedFAQ.AnswerShort != req.AnswerShort {
		t.Fatalf("L2 hit: %+v %v", d, err)
	}

	query := "共享公共日历给同事"
	for i := range 3 {
		if i == 2 {
			s.l1.Purge()
		}
		d, err := s.MatchQuestion(ctx, "", "", query, req.Product)
		if err != nil || d.DirectHit || d.MatchType != "MISS" || len(d.BridgeCandidates) != 1 || d.BridgeCandidates[0].FaqId != item.FAQID {
			t.Fatalf("bridge lookup %d: %+v %v", i, d, err)
		}
		d.BridgeCandidates[0].FaqId = "mutated"
	}
	miss := fmt.Sprintf("faq:miss:%d:%s", v, faqengine.SHA256Hex(req.Product+"|"+faqengine.Normalize(query)))
	if val, _ := env.MiniRedis.Get(miss); val != "1" || env.MiniRedis.TTL(miss) != 17*time.Second {
		t.Fatal("Redis negative key or TTL")
	}
	key := fmt.Sprintf("%d:%s:%s", v, req.Product, faqengine.Normalize(query))
	if entry, ok := s.l1.Peek(key); !ok || time.Until(entry.expires) > 17*time.Second {
		t.Fatal("negative L1 uses wrong lifetime")
	}
	if d, err := s.MatchQuestion(ctx, "", "", req.Question, "云文档"); err != nil || d.DirectHit || len(d.BridgeCandidates) > 0 {
		t.Fatal("cross-product hit")
	}

	req.FAQID = item.FAQID
	req.AnswerShort = "修改后的回答"
	if _, err := s.AdminSave(ctx, req, "admin"); err != nil {
		t.Fatal(err)
	}
	if s.Version() != v+1 {
		t.Fatalf("version=%d", s.Version())
	}
	d, err = s.MatchQuestion(ctx, "", "", req.Question, req.Product)
	if err != nil || !d.DirectHit || d.MatchedFAQ.AnswerShort != req.AnswerShort {
		t.Fatalf("returned prior version %+v %v", d, err)
	}
	if _, err := s.AdminChangeStatus(ctx, item.FAQID, "DISABLED", "admin"); err != nil {
		t.Fatal(err)
	}
	if d, err := s.MatchQuestion(ctx, "", "", req.Question, req.Product); err != nil || d.DirectHit || len(d.BridgeCandidates) > 0 {
		t.Fatalf("disabled FAQ: %+v %v", d, err)
	}
}

func TestSemanticAndBridgeGates(t *testing.T) {
	s := &Service{}
	applyFAQDefaults(&s.cfg)
	hit := func(id string, score float64) faqengine.MatchHit {
		return faqengine.MatchHit{Item: faqengine.DocItem{FAQID: id, AnswerShort: "answer"}, Score: score, Coverage: 0.25}
	}
	top := hit("a", 0.9)
	top.Top2Score = 0.88
	if s.directSemantic(top, nil) {
		t.Fatal("ignored semantic margin")
	}
	lexical := []faqengine.MatchHit{hit("a", s.cfg.LowScore), hit("b", 2)}
	if !s.directSemantic(top, lexical) {
		t.Fatal("matching hybrid evidence rejected")
	}
	if s.directSemantic(top, lexical[1:]) {
		t.Fatal("different FAQ accepted as hybrid evidence")
	}
	top.Top2Score = 0.8
	if !s.directSemantic(top, nil) {
		t.Fatal("strong semantic match rejected")
	}
	got := s.mergeBridges(lexical, []faqengine.MatchHit{top, hit("c", 0.5), hit("d", 0.72), hit("e", 0.7)})
	if len(got) != 3 || got[0].item.FAQID != "a" || got[1].item.FAQID != "b" || got[2].item.FAQID != "d" {
		t.Fatalf("bridge order, filtering or dedup: %+v", got)
	}
}

func TestCloseAndFlushConcurrent(t *testing.T) {
	env := testutil.NewEnv(t)
	s := NewService(env.DB, env.RDB, config.FAQConfig{Enabled: true, QueryLogEnabled: true, HotEnabled: true, IndexRefreshMillis: 250}, "")
	defer s.Close()
	ctx := t.Context()
	if _, err := s.MatchQuestion(ctx, "c", "u", "测试内容", ""); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch i % 3 {
			case 0:
				s.FlushQueryLogs()
			case 1:
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			case 2:
				_, err := s.MatchQuestion(ctx, "c", "u", "测试内容", "")
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("flush and close blocked each other")
	}
	logs, err := s.AdminQueryLogs(ctx, AdminQueryLogFilter{})
	if err != nil || logs.Total < 1 || logs.Items[0].RawQuestion != "" {
		t.Fatalf("flush or redaction failure: %+v %v", logs, err)
	}
}

func TestAdminCommitDuringOtherInstanceRebuild(t *testing.T) {
	env := testutil.NewEnv(t)
	ctx := t.Context()
	cfg := config.FAQConfig{Enabled: true}
	writer := NewService(env.DB, env.RDB, cfg, "")
	defer writer.Close()
	reader := NewService(env.DB, env.RDB, cfg, "")
	defer reader.Close()
	if err := env.MiniRedis.Set(rebuildLockKey, "other|1"); err != nil {
		t.Fatal(err)
	}
	before := reader.Version()
	item, err := writer.AdminSave(ctx, AdminFAQSaveRequest{Question: "怎么在日历里添加订阅", AnswerShort: "点加号"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if writer.Version() != before+1 {
		t.Fatal("local commit not visible while another instance builds")
	}
	if err := reader.RefreshIndexIfChanged(ctx, false); err != nil || reader.Version() != before {
		t.Fatalf("poll did not defer to existing rebuild: %v", err)
	}
	if value, _ := env.MiniRedis.Get(rebuildLockKey); value != "other|1" {
		t.Fatal("other instance's lock overwritten")
	}
	env.MiniRedis.Del(rebuildLockKey)
	if err := reader.RefreshIndexIfChanged(ctx, false); err != nil {
		t.Fatal(err)
	}
	got, err := reader.GetEnabledByID(ctx, item.FAQID)
	if err != nil || got == nil || got.AnswerShort != item.AnswerShort || reader.Version() != writer.Version() {
		t.Fatalf("reader did not catch up: %+v %v", got, err)
	}
}

type pausedRedis struct {
	started chan struct{}
	stopped chan struct{}
}

func (p pausedRedis) DialHook(next redis.DialHook) redis.DialHook { return next }
func (p pausedRedis) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (p pausedRedis) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() != "mget" {
			return next(ctx, cmd)
		}
		close(p.started)
		<-ctx.Done()
		close(p.stopped)
		return ctx.Err()
	}
}

func TestCanceledWaiterAndShutdown(t *testing.T) {
	env := testutil.NewEnv(t)
	p := pausedRedis{started: make(chan struct{}), stopped: make(chan struct{})}
	env.RDB.AddHook(p)
	s := NewService(env.DB, env.RDB, config.FAQConfig{Enabled: true, HitCacheEnabled: true, NegativeCacheEnabled: true}, "")
	defer s.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.MatchQuestion(ctx, "", "", "如何修改头像", ""); done <- err }()
	select {
	case <-p.started:
	case <-time.After(3 * time.Second):
		t.Fatal("Redis lookup not started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("caller blocked on shared work")
	}
	select {
	case <-p.stopped:
		t.Fatal("waiter canceled shared lookup")
	default:
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.stopped:
	default:
		t.Fatal("lookup outlived Close")
	}
}
