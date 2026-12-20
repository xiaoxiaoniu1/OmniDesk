package knowledge_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/knowledge"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type stubAIEngine struct{}

func (stubAIEngine) Health(context.Context) (*aiv1.HealthResponse, error) {
	return &aiv1.HealthResponse{Ok: true}, nil
}

func (stubAIEngine) StreamAgentReply(context.Context, *aiv1.AgentReplyRequest, func(*aiv1.AgentReplyEvent) error) error {
	return nil
}

func (stubAIEngine) ListKnowledgeDocuments(_ context.Context, _ *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	return &aiv1.ListKnowledgeDocumentsResponse{
		Items: []*aiv1.KnowledgeDocumentSummary{
			{Key: "kb/feishu/zh-CN/invoice.md", DocId: "inv_1", Title: "发票指南", Product: "飞书财务", Size: 512, Etag: "etag_1"},
			{Key: "kb/feishu/zh-CN/calendar.md", DocId: "cal_1", Title: "日历订阅", Product: "飞书日历", Size: 256, Etag: "etag_2"},
		},
	}, nil
}

func (stubAIEngine) GetKnowledgeDocument(_ context.Context, key string) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{
		Key:     key,
		DocId:   "inv_1",
		Title:   "发票指南",
		Product: "飞书财务",
		Content: "# 发票指南\n支持专票。",
		Size:    25,
		Etag:    "etag_v1",
	}, nil
}

func (stubAIEngine) SaveKnowledgeDocument(_ context.Context, req *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	if exp := strings.TrimSpace(req.GetExpectedEtag()); exp != "" && exp != "etag_v1" {
		return nil, status.Error(codes.FailedPrecondition, "文档已被其他人更新，请刷新加载最新版本后再保存")
	}
	return &aiv1.KnowledgeDocumentDetail{
		Key:     req.GetKey(),
		DocId:   "inv_1",
		Title:   req.GetTitle(),
		Product: req.GetProduct(),
		Content: req.GetContent(),
		Size:    int64(len(req.GetContent())),
		Etag:    "etag_v2",
	}, nil
}

func (stubAIEngine) TriggerKnowledgeRefresh(_ context.Context, key string, forceFull bool) (*aiv1.KnowledgeRefreshStatus, error) {
	st := "SUCCEEDED"
	if forceFull {
		st = "RUNNING"
	}
	return &aiv1.KnowledgeRefreshStatus{
		Status:        st,
		ProcessedDocs: 2,
		ChildChunks:   18,
	}, nil
}

func (stubAIEngine) GetKnowledgeRefreshStatus(context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{
		Status:        "IDLE",
		ProcessedDocs: 2,
		ChildChunks:   18,
	}, nil
}

func (stubAIEngine) SearchKnowledge(context.Context, *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	return &aiv1.SearchKnowledgeResponse{}, nil
}

func (stubAIEngine) ScoreRagBatch(context.Context, *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	return &aiv1.ScoreRagBatchResponse{}, nil
}

func TestKnowledgeServiceDelegation(t *testing.T) {
	svc := knowledge.NewService(stubAIEngine{})
	ctx := context.Background()

	page, err := svc.ListDocuments(ctx, "", 50, "发票")
	if err != nil || len(page.Items) != 1 || page.Items[0].Key != "kb/feishu/zh-CN/invoice.md" {
		t.Fatalf("ListDocuments unexpected: %+v err=%v", page, err)
	}

	doc, err := svc.GetDocument(ctx, "kb/feishu/zh-CN/invoice.md")
	if err != nil || doc.DocID != "inv_1" || !doc.Editable {
		t.Fatalf("GetDocument unexpected: %+v err=%v", doc, err)
	}

	saved, err := svc.SaveDocument(ctx, knowledge.SaveDocumentRequest{
		Key:     "kb/feishu/zh-CN/invoice.md",
		Etag:    doc.Etag,
		Content: "# 更新正文\n支持电子专票。",
	})
	if err != nil || saved.Content != "# 更新正文\n支持电子专票。" {
		t.Fatalf("SaveDocument unexpected: %+v err=%v", saved, err)
	}

	st, err := svc.GetRefreshStatus(ctx)
	if err != nil || !st.Available || st.Phase != "IDLE" {
		t.Fatalf("GetRefreshStatus unexpected: %+v err=%v", st, err)
	}

	fullRef, err := svc.TriggerFullRefresh(ctx)
	if err != nil || fullRef.Phase != "RUNNING" {
		t.Fatalf("TriggerFullRefresh unexpected: %+v err=%v", fullRef, err)
	}

	docRef, err := svc.TriggerDocumentRefresh(ctx, "kb/feishu/zh-CN/invoice.md")
	if err != nil || docRef.DocumentKey == nil || *docRef.DocumentKey != "kb/feishu/zh-CN/invoice.md" {
		t.Fatalf("TriggerDocumentRefresh unexpected: %+v err=%v", docRef, err)
	}
}

func TestKnowledgeWatchdogWriteLockAndETagMismatch(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	locks := redislock.New(rdb)
	svc := knowledge.NewService(stubAIEngine{}, knowledge.WithRedisLock(locks))
	ctx := context.Background()

	// 1. ETag 不一致时返回业务冲突错误
	_, err := svc.SaveDocument(ctx, knowledge.SaveDocumentRequest{
		Key:     "kb/feishu/zh-CN/invoice.md",
		Etag:    "stale_etag",
		Content: "# 冲突保存\n内容。",
	})
	if err == nil || !strings.Contains(err.Error(), "已被其他人更新") {
		t.Fatalf("expected ETag CAS mismatch error, got %v", err)
	}

	// 2. 当全量刷新或他人编辑持有 knowledge:documents:write 分布式写锁时，并发保存与刷新均被互斥拦截
	heldLease, err := locks.Acquire(ctx, "knowledge:documents:write", redislock.NewOwner(), redislock.Options{
		Lease:    5 * time.Second,
		Watchdog: true,
	})
	if err != nil {
		t.Fatalf("pre-acquire write lock: %v", err)
	}

	if _, err := svc.SaveDocument(ctx, knowledge.SaveDocumentRequest{
		Key:     "kb/feishu/zh-CN/invoice.md",
		Etag:    "etag_v1",
		Content: "# 正常内容",
	}); err == nil || !strings.Contains(err.Error(), "正在保存文档或刷新索引") {
		t.Fatalf("expected concurrent write lock rejection on SaveDocument, got %v", err)
	}

	if _, err := svc.TriggerFullRefresh(ctx); err == nil || !strings.Contains(err.Error(), "正在保存文档或刷新索引") {
		t.Fatalf("expected concurrent write lock rejection on TriggerFullRefresh, got %v", err)
	}

	_ = heldLease.Release(ctx)

	// 3. 释放写锁后携带匹配的 ETag 可正常保存并拿到新版本 ETag
	saved, err := svc.SaveDocument(ctx, knowledge.SaveDocumentRequest{
		Key:     "kb/feishu/zh-CN/invoice.md",
		Etag:    "etag_v1",
		Content: "# 正常更新",
	})
	if err != nil || saved.Etag != "etag_v2" {
		t.Fatalf("expected save success with new etag_v2 after lock release, got saved=%+v err=%v", saved, err)
	}
}
