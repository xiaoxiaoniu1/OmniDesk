package knowledge_test

import (
	"context"
	"testing"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/knowledge"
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
	}, nil
}

func (stubAIEngine) SaveKnowledgeDocument(_ context.Context, req *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{
		Key:     req.GetKey(),
		DocId:   "inv_1",
		Title:   req.GetTitle(),
		Product: req.GetProduct(),
		Content: req.GetContent(),
		Size:    int64(len(req.GetContent())),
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
