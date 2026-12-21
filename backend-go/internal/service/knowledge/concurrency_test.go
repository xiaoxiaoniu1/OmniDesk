package knowledge_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/knowledge"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

type saveProbe struct {
	stubAIEngine
	save func(context.Context, *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error)
}

func (p saveProbe) SaveKnowledgeDocument(ctx context.Context, req *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return p.save(ctx, req)
}

func TestSaveLeaseOwnershipAndCAS(t *testing.T) {
	env := testutil.NewEnv(t)
	opt := knowledge.WithRedisLock(redislock.New(env.RDB))
	other := knowledge.NewService(stubAIEngine{}, opt)
	ctx := t.Context()
	const lock = "knowledge:documents:write"
	req := knowledge.SaveDocumentRequest{Key: " kb/notes.md ", Etag: " etag_v1 ", Content: "正文"}
	engine := saveProbe{save: func(call context.Context, r *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
		if r.Key != "kb/notes.md" || r.ExpectedEtag != "etag_v1" || r.Content != req.Content || !env.MiniRedis.Exists(lock) {
			t.Fatal("RPC missing lease, key or CAS token")
		}
		if _, err := other.TriggerDocumentRefresh(ctx, r.Key); err == nil {
			t.Fatal("other instance bypassed document lock")
		}
		if _, err := other.TriggerFullRefresh(ctx); err == nil {
			t.Fatal("other instance bypassed global lock")
		}
		if _, err := other.SaveDocument(ctx, req); err == nil {
			t.Fatal("other instance overwrote an in-flight document")
		}
		return stubAIEngine{}.SaveKnowledgeDocument(call, r)
	}}
	svc := knowledge.NewService(engine, opt)
	saved, err := svc.SaveDocument(ctx, req)
	if err != nil || saved.Etag != "etag_v2" || env.MiniRedis.Exists(lock) {
		t.Fatalf("save: %+v %v", saved, err)
	}
	req.Etag = "old"
	_, err = other.SaveDocument(ctx, req)
	var biz *errcode.BizError
	if !errors.As(err, &biz) || biz.Code != "B0001" || !strings.Contains(biz.Msg, "已被其他人更新") || env.MiniRedis.Exists(lock) {
		t.Fatalf("CAS conflict not propagated or lock retained: %v", err)
	}
	req.Etag = "etag_v1"
	engine.save = func(_ context.Context, r *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
		env.MiniRedis.Del(lock)
		if err := env.MiniRedis.Set(lock, "successor|1"); err != nil {
			t.Fatal(err)
		}
		return &aiv1.KnowledgeDocumentDetail{Key: r.Key, Etag: "possibly_saved"}, nil
	}
	if _, err := knowledge.NewService(engine, opt).SaveDocument(ctx, req); err == nil {
		t.Fatal("lost lease reported success")
	}
	if value, _ := env.MiniRedis.Get(lock); value != "successor|1" {
		t.Fatal("released another owner's lock")
	}
}

func TestCanceledSaveReleasesLease(t *testing.T) {
	env := testutil.NewEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine := saveProbe{save: func(call context.Context, _ *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
		cancel()
		<-call.Done()
		return nil, call.Err()
	}}
	svc := knowledge.NewService(engine, knowledge.WithRedisLock(redislock.New(env.RDB)))
	_, err := svc.SaveDocument(ctx, knowledge.SaveDocumentRequest{Key: "kb/a.md", Content: "text"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := svc.TriggerFullRefresh(t.Context()); err != nil {
		t.Fatalf("lock leaked after cancel: %v", err)
	}
}

func TestKnowledgeETagFallback(t *testing.T) {
	for _, tc := range []struct{ body, etag string }{
		{"hello", "Fqr0xh3cxeii2r7eDztILNmuqUNN"},
		{strings.Repeat("x", (4<<20)+1), "lpjo84MHk_xWLfYFddxpcNLmxdDB"},
	} {
		svc := knowledge.NewService(legacyDoc{body: tc.body})
		doc, err := svc.GetDocument(t.Context(), "kb/a.md")
		if err != nil || doc.Etag != tc.etag {
			t.Fatalf("wrong Kodo ETag for %d bytes: %v", len(tc.body), err)
		}
	}
}

type legacyDoc struct {
	stubAIEngine
	body string
}

func (l legacyDoc) GetKnowledgeDocument(context.Context, string) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{Content: l.body}, nil
}
