package pygrpc_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/adapter/pygrpc"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type fakeAIServer struct {
	aiv1.UnimplementedAiEngineServiceServer
	cancelObserved chan struct{}
}

func (f *fakeAIServer) Health(ctx context.Context, _ *aiv1.HealthRequest) (*aiv1.HealthResponse, error) {
	return &aiv1.HealthResponse{
		Ok:               true,
		Status:           "SERVING",
		ChatModel:        "qwen-plus",
		JudgeModel:       "qwen-max",
		EmbeddingModel:   "bge-m3",
		JudgeFingerprint: "fp-test-v1",
	}, nil
}

func (f *fakeAIServer) StreamAgentReply(req *aiv1.AgentReplyRequest, stream grpc.ServerStreamingServer[aiv1.AgentReplyEvent]) error {
	if req.GetUserQuestion() == "block-until-cancel" {
		if err := stream.Send(&aiv1.AgentReplyEvent{
			Payload: &aiv1.AgentReplyEvent_Delta{
				Delta: &aiv1.StreamDelta{ChunkSeq: 1, CumulativeText: "思考中..."},
			},
		}); err != nil {
			return err
		}
		<-stream.Context().Done()
		if f.cancelObserved != nil {
			close(f.cancelObserved)
		}
		return status.FromContextError(stream.Context().Err()).Err()
	}

	if err := stream.Send(&aiv1.AgentReplyEvent{
		Payload: &aiv1.AgentReplyEvent_Delta{
			Delta: &aiv1.StreamDelta{ChunkSeq: 1, CumulativeText: "您好，为您解答"},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&aiv1.AgentReplyEvent{
		Payload: &aiv1.AgentReplyEvent_Final{
			Final: &aiv1.FinalReplyResult{
				Content:       "您好，为您解答：" + req.GetUserQuestion(),
				AiReplyStatus: "GENERATED",
			},
		},
	})
}

func (f *fakeAIServer) ListKnowledgeDocuments(ctx context.Context, req *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	return &aiv1.ListKnowledgeDocumentsResponse{
		Items: []*aiv1.KnowledgeDocumentSummary{
			{Key: "kb/feishu/zh-CN/doc1.md", DocId: "doc1", Title: "飞书开票指南", Size: 1024},
		},
		HasMore: false,
	}, nil
}

func (f *fakeAIServer) GetKnowledgeDocument(ctx context.Context, req *aiv1.GetKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{
		Key:     req.GetKey(),
		DocId:   "doc1",
		Title:   "飞书开票指南",
		Product: "飞书",
		Content: "# 开票指南\n支持专票与普票。",
		Size:    42,
	}, nil
}

func (f *fakeAIServer) SaveKnowledgeDocument(ctx context.Context, req *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{
		Key:     req.GetKey(),
		DocId:   "doc1",
		Title:   req.GetTitle(),
		Product: req.GetProduct(),
		Content: req.GetContent(),
		Size:    int64(len(req.GetContent())),
	}, nil
}

func (f *fakeAIServer) TriggerKnowledgeRefresh(ctx context.Context, req *aiv1.TriggerKnowledgeRefreshRequest) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{
		Status:        "SUCCEEDED",
		ProcessedDocs: 3,
		ChildChunks:   24,
	}, nil
}

func (f *fakeAIServer) GetKnowledgeRefreshStatus(ctx context.Context, _ *aiv1.GetKnowledgeRefreshStatusRequest) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{
		Status:        "IDLE",
		ProcessedDocs: 3,
		ChildChunks:   24,
	}, nil
}

func (f *fakeAIServer) SearchKnowledge(ctx context.Context, req *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	return &aiv1.SearchKnowledgeResponse{
		Hits: []*aiv1.SourceCitation{
			{DocId: "doc:1#0", Title: "开票指南", Snippet: "支持增值税专用发票", Score: 0.92},
		},
		RerankStatus: "RERANKED",
	}, nil
}

func (f *fakeAIServer) ScoreRagBatch(ctx context.Context, req *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	res := make([]*aiv1.EvalSampleScore, 0, len(req.GetSamples()))
	for _, s := range req.GetSamples() {
		res = append(res, &aiv1.EvalSampleScore{
			Id:     s.GetId(),
			Scores: map[string]float64{"faithfulness": 0.95},
		})
	}
	return &aiv1.ScoreRagBatchResponse{
		JudgeFingerprint: "fp-test-v1",
		JudgeConfigJson:  `{"model":"qwen-max"}`,
		Results:          res,
	}, nil
}

func setupBufconnClient(t *testing.T, srv *fakeAIServer) *pygrpc.Client {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	gSrv := grpc.NewServer()
	aiv1.RegisterAiEngineServiceServer(gSrv, srv)
	go func() { _ = gSrv.Serve(lis) }()
	t.Cleanup(func() {
		gSrv.Stop()
		_ = lis.Close()
	})

	client, err := pygrpc.NewClient(
		config.AIEngineConfig{GRPCAddr: "passthrough:///bufnet"},
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestPyGRPCClientAllRPCsAndStreamCancellation(t *testing.T) {
	srv := &fakeAIServer{cancelObserved: make(chan struct{})}
	client := setupBufconnClient(t, srv)
	ctx := context.Background()

	h, err := client.Health(ctx)
	if err != nil || !h.GetOk() || h.GetJudgeFingerprint() != "fp-test-v1" {
		t.Fatalf("Health unexpected: resp=%v err=%v", h, err)
	}

	var deltaCount, finalCount int
	err = client.StreamAgentReply(ctx, &aiv1.AgentReplyRequest{UserQuestion: "如何申请专票"}, func(ev *aiv1.AgentReplyEvent) error {
		if ev.GetDelta() != nil {
			deltaCount++
		}
		if ev.GetFinal() != nil {
			finalCount++
		}
		return nil
	})
	if err != nil || deltaCount != 1 || finalCount != 1 {
		t.Fatalf("StreamAgentReply failed: err=%v deltas=%d finals=%d", err, deltaCount, finalCount)
	}

	// 验证客户端取消 context 时可立即中断流并传导到服务端
	cancelCtx, cancel := context.WithCancel(ctx)
	err = client.StreamAgentReply(cancelCtx, &aiv1.AgentReplyRequest{UserQuestion: "block-until-cancel"}, func(ev *aiv1.AgentReplyEvent) error {
		cancel()
		return nil
	})
	if err == nil || (!errors.Is(err, context.Canceled) && status.Code(err) != codes.Canceled) {
		t.Fatalf("expected canceled error, got: %v", err)
	}
	select {
	case <-srv.cancelObserved:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not observe stream context cancellation")
	}

	listResp, err := client.ListKnowledgeDocuments(ctx, &aiv1.ListKnowledgeDocumentsRequest{Limit: 10})
	if err != nil || len(listResp.GetItems()) != 1 {
		t.Fatalf("ListKnowledgeDocuments: %v", err)
	}
	doc, err := client.GetKnowledgeDocument(ctx, "kb/feishu/zh-CN/doc1.md")
	if err != nil || doc.GetDocId() != "doc1" {
		t.Fatalf("GetKnowledgeDocument: %v", err)
	}
	saved, err := client.SaveKnowledgeDocument(ctx, &aiv1.SaveKnowledgeDocumentRequest{
		Key: "kb/feishu/zh-CN/doc1.md", Content: "updated", Title: "T", Product: "飞书",
	})
	if err != nil || saved.GetContent() != "updated" {
		t.Fatalf("SaveKnowledgeDocument: %v", err)
	}
	ref, err := client.TriggerKnowledgeRefresh(ctx, "", true)
	if err != nil || ref.GetStatus() != "SUCCEEDED" {
		t.Fatalf("TriggerKnowledgeRefresh: %v", err)
	}
	refSt, err := client.GetKnowledgeRefreshStatus(ctx)
	if err != nil || refSt.GetStatus() != "IDLE" {
		t.Fatalf("GetKnowledgeRefreshStatus: %v", err)
	}
	searchResp, err := client.SearchKnowledge(ctx, &aiv1.SearchKnowledgeRequest{Query: "专票", TopK: 3})
	if err != nil || len(searchResp.GetHits()) != 1 {
		t.Fatalf("SearchKnowledge: %v", err)
	}
	scoreResp, err := client.ScoreRagBatch(ctx, &aiv1.ScoreRagBatchRequest{
		Samples: []*aiv1.EvalSampleInput{{Id: "s1", UserInput: "q", Response: "a"}},
	})
	if err != nil || len(scoreResp.GetResults()) != 1 {
		t.Fatalf("ScoreRagBatch: %v", err)
	}
}
