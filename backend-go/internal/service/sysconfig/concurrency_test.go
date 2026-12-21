package sysconfig

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"gorm.io/gorm"
)

func TestSaveDoesNotReuseEarlierRead(t *testing.T) {
	env := testutil.NewEnv(t)
	s := NewService(env.DB)
	ctx := t.Context()
	message := "before"
	if _, err := s.SaveWelcome(ctx, &message, "admin"); err != nil {
		t.Fatal(err)
	}
	started, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	var paused atomic.Bool
	if err := env.DB.Callback().Query().After("gorm:query").Register("test:pause_welcome", func(tx *gorm.DB) {
		if tx.Statement.Table == "im_welcome_config" && paused.CompareAndSwap(false, true) {
			close(started)
			<-resume
		}
	}); err != nil {
		t.Fatal(err)
	}
	old := make(chan string, 1)
	go func() { old <- s.GetWelcomeMessage(ctx) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("read did not start")
	}
	message = "after"
	if _, err := s.SaveWelcome(ctx, &message, "admin"); err != nil {
		t.Fatal(err)
	}
	next := make(chan string, 1)
	go func() { next <- s.GetWelcomeMessage(ctx) }()
	select {
	case got := <-next:
		if got != "after" {
			t.Fatalf("post-commit read: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("new read joined pre-commit query")
	}
	unblock()
	if got := <-old; got != "before" {
		t.Fatalf("old result=%q", got)
	}
	if got := s.GetWelcomeMessage(ctx); got != "after" {
		t.Fatalf("old read poisoned cache: %q", got)
	}
}

func TestConcurrentDialogReadsOwnValuesAndSeeOtherInstances(t *testing.T) {
	env := testutil.NewEnv(t)
	s, other := NewService(env.DB), NewService(env.DB)
	ctx := t.Context()
	agent, human := 8, 48
	saved, err := s.SaveDialog(ctx, &agent, &human, "admin")
	if err != nil {
		t.Fatal(err)
	}
	agent = 42
	if *saved.AgentSessionTTLHours != 8 {
		t.Fatal("response retains request pointer")
	}
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := s.GetDialog(ctx)
			if err != nil || got.AgentEffectiveHours != 8 || got.HumanEffectiveHours != 48 {
				t.Errorf("read: %+v %v", got, err)
				return
			}
			*got.AgentSessionTTLHours = 0
			*got.HumanSessionTTLHours = 0
		}()
	}
	wg.Wait()
	if _, err := other.SaveDialog(ctx, &agent, nil, "staff"); err != nil {
		t.Fatal(err)
	}
	if a, h := s.GetDialogTTLHours(ctx); a != 42 || h != HumanDefaultHours {
		t.Fatalf("stale dialog values %d/%d", a, h)
	}
}
