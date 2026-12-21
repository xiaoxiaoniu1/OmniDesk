package prompt

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"gorm.io/gorm"
)

// 在 SQL 已返回、调用方尚未使用结果时暂停一次，精确重现读取与提交的交错。
func pauseQuery(t *testing.T, db *gorm.DB, table string) (<-chan struct{}, func()) {
	t.Helper()
	started, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(unblock)
	var once atomic.Bool
	err := db.Callback().Query().After("gorm:query").Register("test:pause", func(tx *gorm.DB) {
		if tx.Statement.Table == table && once.CompareAndSwap(false, true) {
			close(started)
			<-resume
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return started, unblock
}

func TestActivePromptsLateReadCannotRepopulateInvalidatedCache(t *testing.T) {
	env := testutil.NewEnv(t)
	s := NewService(env.DB)
	ctx := t.Context()
	key := string(KeyTextReply)
	draft, err := s.Create(ctx, key, "new", "new content", "admin")
	if err != nil {
		t.Fatal(err)
	}
	loaded, resume := pauseQuery(t, env.DB, "system_prompt")
	done := make(chan error, 1)
	go func() { _, _, err := s.Current(ctx, KeyTextReply); done <- err }()
	select {
	case <-loaded:
	case <-time.After(3 * time.Second):
		t.Fatal("cache load never started")
	}
	if _, err := s.Activate(ctx, draft.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	resume()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	contents, revisions, err := s.ActivePrompts(ctx)
	if err != nil || contents[key] != draft.Content || revisions[key] != draft.Revision {
		t.Fatal("stale snapshot after publish")
	}
	contents[key] = "changed by consumer"
	delete(revisions, key)
	content, rev, err := s.Current(ctx, KeyTextReply)
	if err != nil || content != draft.Content || rev != draft.Revision {
		t.Fatal("consumer mutated cache")
	}
}

func TestVersionChangeRechecksTargetInTransaction(t *testing.T) {
	for _, action := range []string{"disable after switch", "activate after delete"} {
		t.Run(action, func(t *testing.T) {
			env := testutil.NewEnv(t)
			s := NewService(env.DB)
			ctx := t.Context()
			key := string(KeyRagReply)
			first, err := s.Create(ctx, key, "first", "first", "admin")
			if err != nil {
				t.Fatal(err)
			}
			second, err := s.Create(ctx, key, "second", "second", "admin")
			if err != nil {
				t.Fatal(err)
			}
			switching := action == "disable after switch"
			if switching {
				if _, err := s.Activate(ctx, first.ID, "admin"); err != nil {
					t.Fatal(err)
				}
			}
			loaded, resume := pauseQuery(t, env.DB, "system_prompt_version")
			done := make(chan error, 1)
			go func() {
				change := s.Activate
				if switching {
					change = s.Disable
				}
				_, err := change(ctx, first.ID, "admin")
				done <- err
			}()
			select {
			case <-loaded:
			case <-time.After(3 * time.Second):
				t.Fatal("lookup never started")
			}
			if _, err := s.Activate(ctx, second.ID, "admin"); err != nil {
				t.Fatal(err)
			}
			if !switching {
				if err := s.Delete(ctx, first.ID, "admin"); err != nil {
					t.Fatal(err)
				}
			}
			resume()
			if err := <-done; (err == nil) != switching {
				t.Fatalf("stale operation: %v", err)
			}
			var active []model.SystemPromptVersion
			if err := env.DB.Where("type = ? AND enabled = 1", key).Find(&active).Error; err != nil || len(active) != 1 || active[0].ID != second.ID {
				t.Fatalf("wrong active version: count=%d err=%v", len(active), err)
			}
			content, rev, err := s.Current(ctx, KeyRagReply)
			if err != nil || content != second.Content || rev != second.Revision {
				t.Fatal("version and current table diverged")
			}
		})
	}
}

func TestSeedIdempotenceAndConcurrentActivation(t *testing.T) {
	env := testutil.NewEnv(t)
	key := string(KeyIntentClassify)
	row := model.SystemPrompt{PromptKey: key, Content: "legacy", UpdatedBy: "system"}
	if err := env.DB.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	s := NewService(env.DB)
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	versions, err := s.List(ctx, key)
	if err != nil || len(versions) != 2 {
		t.Fatalf("upgrade history count=%d err=%v", len(versions), err)
	}
	content, _, err := s.Current(ctx, KeyIntentClassify)
	if err != nil || content != specByKey[KeyIntentClassify].DefaultContent {
		t.Fatal("legacy template not upgraded")
	}

	var wg sync.WaitGroup
	for i := range 8 {
		name := fmt.Sprintf("custom %d", i)
		draft, err := s.Create(ctx, key, name, name, "admin")
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Activate(ctx, draft.ID, "admin"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	content, rev, err := s.Current(ctx, KeyIntentClassify)
	if err != nil || rev != RevisionOf(content) {
		t.Fatalf("revision mismatch: %v", err)
	}
	versions, err = s.List(ctx, key)
	if err != nil || len(versions) != 10 {
		t.Fatalf("unexpected seed count=%d err=%v", len(versions), err)
	}
	n := 0
	for _, v := range versions {
		if v.Enabled {
			n++
			if v.Content != content || v.CreatedBy != "admin" {
				t.Fatal("seed overwrote custom prompt")
			}
		}
	}
	if n != 1 {
		t.Fatalf("enabled versions=%d", n)
	}
}
