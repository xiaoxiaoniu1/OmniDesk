package eval_test

import (
	"context"
	"testing"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/eval"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/faq"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

type mockEvalAI struct {
	fingerprint string
	scoreVal    float64
}

func (m *mockEvalAI) Health(context.Context) (*aiv1.HealthResponse, error) {
	return &aiv1.HealthResponse{
		Ok:               true,
		Status:           "SERVING",
		JudgeModel:       "qwen-max",
		EmbeddingModel:   "bge-m3",
		JudgeFingerprint: m.fingerprint,
	}, nil
}

func (m *mockEvalAI) StreamAgentReply(_ context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error {
	ctxJSON := `[{"docId":"doc:feishu_vat#0","product":"飞书财务","title":"专票说明","sourceUrl":"https://feishu.cn/vat","text":"支持申请增值税专用发票，需上传一般纳税人资质证明","score":0.91}]`
	return onEvent(&aiv1.AgentReplyEvent{
		Payload: &aiv1.AgentReplyEvent_Final{
			Final: &aiv1.FinalReplyResult{
				Content:       "支持申请增值税专用发票，请上传一般纳税人资质证明。",
				AiReplyStatus: "GENERATED",
				Trace: &aiv1.TraceSnapshot{
					Channel:               "RAG_DOC",
					Intent:                "KNOWLEDGE_QA",
					RetrievalStrategy:     "HYBRID_PARENT_CHILD",
					RewrittenQueries:      []string{req.GetUserQuestion()},
					RetrievedContextsJson: ctxJSON,
					UsedSourceIds:         []string{"doc:feishu_vat#0"},
					AnswerStatus:          "GENERATED",
					RerankStatus:          "RERANKED",
					ElapsedMs:             45,
					RerankMs:              12,
				},
			},
		},
	})
}

func (m *mockEvalAI) ListKnowledgeDocuments(context.Context, *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	return &aiv1.ListKnowledgeDocumentsResponse{}, nil
}
func (m *mockEvalAI) GetKnowledgeDocument(context.Context, string) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{}, nil
}
func (m *mockEvalAI) SaveKnowledgeDocument(context.Context, *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return &aiv1.KnowledgeDocumentDetail{}, nil
}
func (m *mockEvalAI) TriggerKnowledgeRefresh(context.Context, string, bool) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{}, nil
}
func (m *mockEvalAI) GetKnowledgeRefreshStatus(context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
	return &aiv1.KnowledgeRefreshStatus{}, nil
}
func (m *mockEvalAI) SearchKnowledge(context.Context, *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	return &aiv1.SearchKnowledgeResponse{}, nil
}

func (m *mockEvalAI) ScoreRagBatch(_ context.Context, req *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	out := make([]*aiv1.EvalSampleScore, 0, len(req.GetSamples()))
	for _, s := range req.GetSamples() {
		scores := make(map[string]float64)
		for _, metric := range req.GetMetrics() {
			scores[metric] = m.scoreVal
		}
		out = append(out, &aiv1.EvalSampleScore{
			Id:                s.GetId(),
			Scores:            scores,
			MetricDetailsJson: `{"judge":"ok"}`,
		})
	}
	return &aiv1.ScoreRagBatchResponse{
		JudgeFingerprint: m.fingerprint,
		JudgeConfigJson:  `{"model":"qwen-max"}`,
		Results:          out,
	}, nil
}

func TestRagEvalDatasetBootstrapRunLifecycleCompareAndTraces(t *testing.T) {
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	faqSvc := faq.NewService(env.DB, env.RDB, config.FAQConfig{
		Enabled:        true,
		TopK:           5,
		MinExactLength: 4,
		HighScore:      2.5,
		LowScore:       1.2,
	}, "")
	defer faqSvc.Close()

	ctx := context.Background()
	_, err := faqSvc.AdminSave(ctx, faq.AdminFAQSaveRequest{
		Product:     "飞书账号",
		Question:    "如何重置飞书登录密码",
		AnswerShort: "在登录页点击忘记密码并通过手机号验证码重置。",
		Status:      "ENABLED",
	}, "admin_1")
	if err != nil {
		t.Fatalf("seed FAQ: %v", err)
	}

	aiMock := &mockEvalAI{fingerprint: "judge-fp-2026", scoreVal: 0.85}
	evalSvc := eval.NewService(env.DB, env.RDB, config.EvalConfig{
		Enabled:            true,
		TraceEnabled:       true,
		ScoreTimeoutSecs:   10,
		ScoreConcurrency:   2,
		TraceRetentionDays: 30,
	}, faqSvc, aiMock, nil)
	defer evalSvc.Close()

	// 1. 验证仓库默认基准集 bootstrap-default 可直接解析 docs/rag-retrieval-cases.jsonl
	bootDS, err := evalSvc.BootstrapDefaultDataset(ctx, "admin_1")
	if err != nil || bootDS.CaseCount == 0 {
		t.Fatalf("BootstrapDefaultDataset failed: ds=%+v err=%v", bootDS, err)
	}

	// 2. 创建独立测试集并导入双通道用例（1 条命中 FAQ_DIRECT，1 条命中 RAG_DOC + 证据短语核验）
	ds, err := evalSvc.CreateDataset(ctx, "双通道单元测试集", "覆盖 FAQ 直出与 RAG 证据校验", "admin_1")
	if err != nil {
		t.Fatalf("CreateDataset: %v", err)
	}
	jsonl := `{"id":"c_faq_1","question":"如何重置飞书登录密码","expected_channel":"FAQ","expected_behavior":"ANSWER","reference":"通过忘记密码手机号验证码重置"}` + "\n" +
		`{"id":"c_rag_2","question":"企业如何开具增值税专票","expected_channel":"RAG","expected_behavior":"ANSWER","doc_id":"feishu_vat","evidence":["增值税专用发票","一般纳税人资质证明"],"reference":"支持专票并需一般纳税人证明"}`

	imp, err := evalSvc.ImportJSONL(ctx, ds.DatasetID, jsonl, "")
	if err != nil || imp.Created != 2 || imp.TotalCount != 2 {
		t.Fatalf("ImportJSONL unexpected: %+v err=%v", imp, err)
	}

	// 3. 启动第一批离线评测并等待后台异步协程完成
	run1, err := evalSvc.StartOfflineRun(ctx, eval.StartRunRequest{
		DatasetID:   ds.DatasetID,
		Name:        "基线批次-v1",
		ChannelMode: "DUAL_CHANNEL",
	}, "admin_1")
	if err != nil {
		t.Fatalf("StartOfflineRun 1: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	done1, err := evalSvc.WaitForRun(waitCtx, run1.RunID)
	if err != nil || done1.Status != eval.StatusSucceeded || done1.ScoredCases != 2 {
		t.Fatalf("run1 did not succeed: %+v err=%v", done1, err)
	}

	resPage, err := evalSvc.ListResults(ctx, run1.RunID, "", "", "", nil, "", 1, 10)
	if err != nil || resPage.Total != 2 {
		t.Fatalf("ListResults unexpected: %+v err=%v", resPage, err)
	}
	// 验证第 1 题命中 FAQ_DIRECT，第 2 题命中 RAG_DOC 且黄金证据通过 + 人工复核可更新
	if resPage.Items[0].ActualChannel != eval.ChannelFAQDirect {
		t.Fatalf("case 1 expected FAQ_DIRECT, got %s", resPage.Items[0].ActualChannel)
	}
	if resPage.Items[1].ActualChannel != eval.ChannelRAGDoc || resPage.Items[1].SourceEvidencePassed == nil || !*resPage.Items[1].SourceEvidencePassed {
		t.Fatalf("case 2 expected RAG_DOC with SourceEvidencePassed=true, got: %+v", resPage.Items[1])
	}
	revRes, err := evalSvc.ReviewResult(ctx, resPage.Items[1].ResultID, "CONFIRMED", "人工复核确认准确")
	if err != nil || revRes.ReviewStatus != "CONFIRMED" {
		t.Fatalf("ReviewResult failed: %+v err=%v", revRes, err)
	}

	// 4. 调整分数后启动第二批同裁判指纹离线评测，验证 CompareRuns 双版本对比
	aiMock.scoreVal = 0.95
	run2, err := evalSvc.StartOfflineRun(ctx, eval.StartRunRequest{
		DatasetID:   ds.DatasetID,
		Name:        "优化批次-v2",
		ChannelMode: "DUAL_CHANNEL",
	}, "admin_1")
	if err != nil {
		t.Fatalf("StartOfflineRun 2: %v", err)
	}
	done2, err := evalSvc.WaitForRun(waitCtx, run2.RunID)
	if err != nil || done2.Status != eval.StatusSucceeded {
		t.Fatalf("run2 did not succeed: %+v err=%v", done2, err)
	}

	cmp, err := evalSvc.CompareRuns(ctx, run1.RunID, run2.RunID)
	if err != nil || cmp.MatchedCases != 2 || cmp.ImprovedCases != 2 {
		t.Fatalf("CompareRuns unexpected: %+v err=%v", cmp, err)
	}

	// 5. 线上问答 Trace 记录、客户点踩回填、一键沉淀为用例及线上抽样评测
	if err := evalSvc.RecordTrace(ctx, port.EvalTraceInput{
		ConversationID: "conv_online_1",
		SessionID:      "sess_online_1",
		UserMessageID:  "umsg_1",
		AIMessageID:    "aimsg_1",
		UserQuestion:   "飞书文档如何导出为 Word 格式？",
		Channel:        "RAG_DOC",
		AnswerText:     "点击右上角菜单选择导出为 Word（.docx）。",
		AnswerStatus:   "GENERATED",
		ElapsedMs:      120,
	}); err != nil {
		t.Fatalf("RecordTrace: %v", err)
	}
	if err := evalSvc.UpdateFeedbackByAIMessage(ctx, "aimsg_1", "DOWN"); err != nil {
		t.Fatalf("UpdateFeedbackByAIMessage: %v", err)
	}

	tracesPage, err := evalSvc.ListTraces(ctx, "", "DOWN", "", nil, "", "", "", 1, 10)
	if err != nil || tracesPage.Total != 1 {
		t.Fatalf("ListTraces expected 1 DOWN trace, got: %+v err=%v", tracesPage, err)
	}
	promoted, err := evalSvc.PromoteTrace(ctx, tracesPage.Items[0].TraceID, eval.PromoteTraceRequest{
		DatasetID:       ds.DatasetID,
		ExpectedChannel: "RAG",
		ReferenceAnswer: "右上角三点菜单 -> 导出 -> Word",
	})
	if err != nil || promoted.CaseID == "" {
		t.Fatalf("PromoteTrace failed: %+v err=%v", promoted, err)
	}

	onlineRun, err := evalSvc.StartOnlineSampleRun(ctx, eval.OnlineSampleRequest{
		Name:     "线上点踩抽样",
		Feedback: "DOWN",
	}, "admin_1")
	if err != nil {
		t.Fatalf("StartOnlineSampleRun: %v", err)
	}
	doneOnline, err := evalSvc.WaitForRun(waitCtx, onlineRun.RunID)
	if err != nil || doneOnline.Status != eval.StatusSucceeded || doneOnline.TotalCases != 1 {
		t.Fatalf("online sample run failed: %+v err=%v", doneOnline, err)
	}

	overview, err := evalSvc.Overview(ctx, 10)
	if err != nil || overview.LatestRun == nil || len(overview.Trends) < 2 {
		t.Fatalf("Overview unexpected: %+v err=%v", overview, err)
	}

	for _, h := range evalSvc.ScheduleHandlers() {
		if _, err := h.Execute(ctx); err != nil {
			t.Fatalf("eval schedule handler %s failed: %v", h.ScriptCode(), err)
		}
	}
}
