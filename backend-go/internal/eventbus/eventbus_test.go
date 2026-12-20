package eventbus_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/eventbus"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

type mockRealtime struct {
	mu         sync.Mutex
	deliveries []port.AudienceDelivery
	deltas     [][]byte
}

func (m *mockRealtime) DeliverToAudience(_ context.Context, d port.AudienceDelivery) error {
	m.mu.Lock()
	m.deliveries = append(m.deliveries, d)
	m.mu.Unlock()
	return nil
}

func (m *mockRealtime) PushToCustomer(_ context.Context, _ string, frameJSON []byte) error {
	m.mu.Lock()
	m.deltas = append(m.deltas, frameJSON)
	m.mu.Unlock()
	return nil
}

func (m *mockRealtime) IsStaffOnline(_ context.Context, _ string) bool { return false }
func (m *mockRealtime) OnlineStaffIDs(_ context.Context) []string      { return nil }

type mockFAQ struct {
	decision *port.FAQMatchDecision
}

func (m *mockFAQ) MatchQuestion(_ context.Context, _, _, _, _ string) (*port.FAQMatchDecision, error) {
	return m.decision, nil
}
func (m *mockFAQ) GetEnabledByID(_ context.Context, _ string) (*port.FAQItemDetail, error) {
	return nil, nil
}
func (m *mockFAQ) Suggestions(_ context.Context, _ string, _ int) ([]port.FAQSuggestionItem, error) {
	return nil, nil
}
func (m *mockFAQ) SearchSuggestions(_ context.Context, _, _ string, _ int) ([]port.FAQSuggestionItem, error) {
	return nil, nil
}
func (m *mockFAQ) RecordFeedback(_ context.Context, _, _, _ string, _ bool) error { return nil }
func (m *mockFAQ) RefreshIndexIfChanged(_ context.Context, _ bool) error          { return nil }

type mockAIEngine struct {
	streamFn func(ctx context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error
}

func (m *mockAIEngine) Health(_ context.Context) (*aiv1.HealthResponse, error) {
	return &aiv1.HealthResponse{Ok: true}, nil
}
func (m *mockAIEngine) StreamAgentReply(ctx context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error {
	return m.streamFn(ctx, req, onEvent)
}
func (m *mockAIEngine) ListKnowledgeDocuments(_ context.Context, _ *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	return nil, nil
}
func (m *mockAIEngine) GetKnowledgeDocument(_ context.Context, _ string) (*aiv1.KnowledgeDocumentDetail, error) {
	return nil, nil
}
func (m *mockAIEngine) SaveKnowledgeDocument(_ context.Context, _ *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return nil, nil
}
func (m *mockAIEngine) TriggerKnowledgeRefresh(_ context.Context, _ string, _ bool) (*aiv1.KnowledgeRefreshStatus, error) {
	return nil, nil
}
func (m *mockAIEngine) GetKnowledgeRefreshStatus(_ context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
	return nil, nil
}
func (m *mockAIEngine) SearchKnowledge(_ context.Context, _ *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	return nil, nil
}
func (m *mockAIEngine) ScoreRagBatch(_ context.Context, _ *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	return nil, nil
}

type mockEvalRecorder struct {
	mu        sync.Mutex
	traces    []port.EvalTraceInput
	feedbacks map[string]string
}

func (m *mockEvalRecorder) RecordTrace(_ context.Context, in port.EvalTraceInput) error {
	m.mu.Lock()
	m.traces = append(m.traces, in)
	m.mu.Unlock()
	return nil
}

func (m *mockEvalRecorder) UpdateFeedbackByAIMessage(_ context.Context, aiMessageID, feedback string) error {
	m.mu.Lock()
	if m.feedbacks == nil {
		m.feedbacks = make(map[string]string)
	}
	m.feedbacks[aiMessageID] = feedback
	m.mu.Unlock()
	return nil
}

func TestEventBusStreamingAIReplyAndDirectFAQ(t *testing.T) {
	env := testutil.NewEnv(t)
	sqlDB, err := env.DB.DB()
	if err != nil {
		t.Fatalf("get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)

	cfg := &config.Config{
		Kafka: config.KafkaConfig{
			Enabled: false, // 测本地降级直投模式
		},
		IM: config.IMConfig{
			OutboxPollMillis:    50,
			OutboxBatchSize:     20,
			OutboxLeaseSeconds:  10,
			OutboxMaxAttempts:   5,
			ReplyLeaseSeconds:   30,
			ReplyTimeoutSeconds: 10,
		},
	}

	rt := &mockRealtime{}
	faq := &mockFAQ{}
	evalRec := &mockEvalRecorder{}
	ai := &mockAIEngine{
		streamFn: func(_ context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error {
			_ = onEvent(&aiv1.AgentReplyEvent{
				Payload: &aiv1.AgentReplyEvent_Delta{
					Delta: &aiv1.StreamDelta{
						ChunkSeq:            1,
						CumulativeReasoning: "正在检索知识库…",
						CumulativeText:      "飞书日历支持",
					},
				},
			})
			_ = onEvent(&aiv1.AgentReplyEvent{
				Payload: &aiv1.AgentReplyEvent_Delta{
					Delta: &aiv1.StreamDelta{
						ChunkSeq:            2,
						CumulativeReasoning: "正在检索知识库…",
						CumulativeText:      "飞书日历支持订阅公共日历 [资料 1]",
					},
				},
			})
			return onEvent(&aiv1.AgentReplyEvent{
				Payload: &aiv1.AgentReplyEvent_Final{
					Final: &aiv1.FinalReplyResult{
						Content:       "飞书日历支持订阅公共日历 [资料 1]",
						AiReplyStatus: "GENERATED",
						Sources: []*aiv1.SourceCitation{
							{
								DocId: "doc_cal_1",
								Title: "飞书日历使用指南",
								Url:   "https://docs.example.com/calendar",
							},
						},
						Trace: &aiv1.TraceSnapshot{
							Channel:      "RAG_DOC",
							AnswerStatus: "GENERATED",
							ElapsedMs:    42,
						},
					},
				},
			})
		},
	}

	signer := kodo.NewSigner(cfg.Kodo)
	bus := eventbus.NewBus(cfg, env.DB, env.RDB, signer, rt, faq, ai, nil, evalRec)
	chatSvc := imservice.NewChatService(cfg, env.DB, env.RDB, signer, nil, faq, bus, rt, evalRec)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Start(ctx)
	defer bus.Stop()

	custID := ids.NewID()
	conv, err := chatSvc.OpenForCustomer(ctx, custID)
	if err != nil {
		t.Fatalf("OpenForCustomer: %v", err)
	}

	// 1. 发送普通问题 -> 走 AiEnginePort 流式生成 + 落库 AI 消息 + AgentTask SUCCEEDED + EvalTrace
	sentMsg, err := chatSvc.SendMessage(ctx, port.ActorCustomer, custID, conv.ConversationID, ids.NewID(), "如何订阅公共日历？", nil)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if sentMsg.TurnGenerationID == nil {
		t.Fatalf("expected TurnGenerationID on AI_AGENT customer message")
	}

	deadline := time.Now().Add(4 * time.Second)
	var aiPersisted model.IMMessage
	for time.Now().Before(deadline) {
		if err := env.DB.Where("source_generation_id = ?", *sentMsg.TurnGenerationID).First(&aiPersisted).Error; err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if aiPersisted.MessageID == "" {
		t.Fatalf("timed out waiting for AI message persistence")
	}

	parsedWire := imservice.ParseMessageWire(aiPersisted)
	if parsedWire.Content != "飞书日历支持订阅公共日历" {
		t.Fatalf("expected citations stripped from AI message, got %q", parsedWire.Content)
	}
	if len(parsedWire.Sources) != 1 || parsedWire.Sources[0].URL != "https://docs.example.com/calendar" {
		t.Fatalf("expected 1 citation source, got %+v", parsedWire.Sources)
	}

	var task model.AgentTask
	if err := env.DB.Where("generation_id = ?", *sentMsg.TurnGenerationID).First(&task).Error; err != nil {
		t.Fatalf("expected AgentTask persisted: %v", err)
	}
	if task.Status != "SUCCEEDED" || task.UserVisible != 1 {
		t.Fatalf("expected AgentTask SUCCEEDED & user_visible=1, got %+v", task)
	}

	rt.mu.Lock()
	deltaCnt := len(rt.deltas)
	delivCnt := len(rt.deliveries)
	rt.mu.Unlock()
	if deltaCnt < 2 {
		t.Fatalf("expected >= 2 streamed ai.message.delta frames, got %d", deltaCnt)
	}
	if delivCnt == 0 {
		t.Fatalf("expected realtime audience deliveries (%s)", ws.AudienceCustomer)
	}

	// 2. 配置 FAQ DirectHit -> 下一轮直接命中 FAQ，不调用流式 AI
	faqID := ids.NewID()
	faq.decision = &port.FAQMatchDecision{
		DirectHit: true,
		MatchType: "EXACT",
		MatchedFAQ: &port.FAQItemDetail{
			FAQID:         faqID,
			Product:       "飞书考勤",
			Question:      "怎么补卡？",
			AnswerShort:   "在飞书工作台进入假勤应用提交补卡申请。",
			AnswerDetail:  "1. 打开工作台；2. 点击假勤；3. 选择异常日期点击补卡。",
			SourceURL:     "https://docs.example.com/attendance",
			SourceArticle: "考勤补卡说明",
		},
	}

	sentFAQ, err := chatSvc.SendMessage(ctx, port.ActorCustomer, custID, conv.ConversationID, ids.NewID(), "怎么补卡？", nil)
	if err != nil {
		t.Fatalf("SendMessage FAQ: %v", err)
	}

	var faqAIMsg model.IMMessage
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if err := env.DB.Where("source_generation_id = ?", *sentFAQ.TurnGenerationID).First(&faqAIMsg).Error; err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if faqAIMsg.MessageID == "" {
		t.Fatalf("timed out waiting for FAQ direct hit AI message")
	}
	faqWire := imservice.ParseMessageWire(faqAIMsg)
	if faqWire.FAQID == nil || *faqWire.FAQID != faqID {
		t.Fatalf("expected faq_id=%s in content_json, got %+v", faqID, faqWire.FAQID)
	}

	// 等待 Outbox 全部投递完成并校验状态 DONE
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var pendingCnt int64
		env.DB.Model(&model.IMOutbox{}).Where("status <> ?", "DONE").Count(&pendingCnt)
		if pendingCnt == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	var remaining int64
	env.DB.Model(&model.IMOutbox{}).Where("status <> ?", "DONE").Count(&remaining)
	if remaining != 0 {
		var rows []model.IMOutbox
		env.DB.Find(&rows)
		raw, _ := json.Marshal(rows)
		t.Fatalf("expected all outbox rows DONE, remaining=%d rows=%s", remaining, string(raw))
	}

	evalRec.mu.Lock()
	traceCount := len(evalRec.traces)
	evalRec.mu.Unlock()
	if traceCount != 2 {
		t.Fatalf("expected 2 eval traces recorded, got %d", traceCount)
	}
}

func TestEventBusFallbackHandoffAndKafkaUnreachableFallback(t *testing.T) {
	env := testutil.NewEnv(t)
	sqlDB, _ := env.DB.DB()
	sqlDB.SetMaxOpenConns(1)

	// 启用 Kafka 但配置不可达端口，验证无缝降级至本地直投 + FallbackHandoff -> AgentTask FAILED
	cfg := &config.Config{
		Kafka: config.KafkaConfig{
			Enabled:       true,
			Brokers:       []string{"127.0.0.1:59998"},
			TopicRealtime: "omnidesk.im.realtime",
			TopicAIReply:  "omnidesk.ai.reply",
			ConsumerGroup: "test-group",
		},
		IM: config.IMConfig{
			OutboxPollMillis:    40,
			OutboxBatchSize:     10,
			OutboxMaxAttempts:   3,
			ReplyTimeoutSeconds: 5,
		},
	}

	rt := &mockRealtime{}
	ai := &mockAIEngine{
		streamFn: func(_ context.Context, _ *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error {
			return onEvent(&aiv1.AgentReplyEvent{
				Payload: &aiv1.AgentReplyEvent_Fallback{
					Fallback: &aiv1.FallbackHandoff{
						Message:   "当前问题较复杂，建议转人工客服协助。",
						ErrorCode: "MODEL_ERROR",
						Card: &aiv1.CardPayload{
							Type:        "HANDOFF",
							Title:       "转接人工客服",
							Description: "点击转接",
							ActionText:  "转人工",
						},
					},
				},
			})
		},
	}

	signer := kodo.NewSigner(cfg.Kodo)
	bus := eventbus.NewBus(cfg, env.DB, env.RDB, signer, rt, nil, ai, nil, nil)
	chatSvc := imservice.NewChatService(cfg, env.DB, env.RDB, signer, nil, nil, bus, rt, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Start(ctx)
	defer bus.Stop()

	custID := ids.NewID()
	conv, err := chatSvc.OpenForCustomer(ctx, custID)
	if err != nil {
		t.Fatalf("OpenForCustomer: %v", err)
	}
	sent, err := chatSvc.SendMessage(ctx, port.ActorCustomer, custID, conv.ConversationID, ids.NewID(), "复杂报销故障", nil)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	var fallbackMsg model.IMMessage
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if err := env.DB.Where("source_generation_id = ?", *sent.TurnGenerationID).First(&fallbackMsg).Error; err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if fallbackMsg.MessageID == "" {
		t.Fatalf("expected fallback message persisted")
	}
	w := imservice.ParseMessageWire(fallbackMsg)
	if w.Card == nil || w.Card.Type != "human_handoff" {
		t.Fatalf("expected normalized human_handoff card, got %+v", w.Card)
	}

	var task model.AgentTask
	if err := env.DB.Where("generation_id = ?", *sent.TurnGenerationID).First(&task).Error; err != nil {
		t.Fatalf("expected AgentTask: %v", err)
	}
	if task.Status != "FAILED" {
		t.Fatalf("expected AgentTask status FAILED on FallbackHandoff, got %s", task.Status)
	}
}

func TestEventBusSupplementCoalescingPreemptionAndInstantRelay(t *testing.T) {
	env := testutil.NewEnv(t)
	sqlDB, _ := env.DB.DB()
	sqlDB.SetMaxOpenConns(1)

	// 故意将 OutboxPollMillis 设为 10 秒，验证第一轮被追问抢占后无需依赖 Outbox 退避轮询，即可在持锁态原地 0ms 接力最新轮次
	cfg := &config.Config{
		Kafka: config.KafkaConfig{Enabled: false},
		IM: config.IMConfig{
			OutboxPollMillis:    10000,
			OutboxBatchSize:     10,
			OutboxLeaseSeconds:  10,
			OutboxMaxAttempts:   5,
			ReplyLeaseSeconds:   30,
			ReplyTimeoutSeconds: 10,
		},
	}

	firstEntered := make(chan struct{})
	secondSent := make(chan struct{})
	var mu sync.Mutex
	var seenQuestions []string

	ai := &mockAIEngine{
		streamFn: func(_ context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error {
			mu.Lock()
			callIdx := len(seenQuestions)
			seenQuestions = append(seenQuestions, req.GetUserQuestion())
			mu.Unlock()

			if callIdx == 0 {
				close(firstEntered)
				<-secondSent
				// 此时客户已发出第二条补充消息，onEvent 会检测到 GenerationID 已被抢占并立即返回 context.Canceled
				if err := onEvent(&aiv1.AgentReplyEvent{
					Payload: &aiv1.AgentReplyEvent_Delta{
						Delta: &aiv1.StreamDelta{ChunkSeq: 1, CumulativeText: "旧轮次草稿"},
					},
				}); err != nil {
					return err
				}
			}

			return onEvent(&aiv1.AgentReplyEvent{
				Payload: &aiv1.AgentReplyEvent_Final{
					Final: &aiv1.FinalReplyResult{
						Content:       "已为您记录完整开票信息：" + req.GetUserQuestion(),
						AiReplyStatus: "GENERATED",
					},
				},
			})
		},
	}

	rt := &mockRealtime{}
	signer := kodo.NewSigner(cfg.Kodo)
	bus := eventbus.NewBus(cfg, env.DB, env.RDB, signer, rt, nil, ai, nil, nil)
	chatSvc := imservice.NewChatService(cfg, env.DB, env.RDB, signer, nil, nil, bus, rt, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Start(ctx)
	defer bus.Stop()

	custID := ids.NewID()
	conv, err := chatSvc.OpenForCustomer(ctx, custID)
	if err != nil {
		t.Fatalf("OpenForCustomer: %v", err)
	}

	msg1, err := chatSvc.SendMessage(ctx, port.ActorCustomer, custID, conv.ConversationID, ids.NewID(), "我要申请开具专票", nil)
	if err != nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	<-firstEntered

	msg2, err := chatSvc.SendMessage(ctx, port.ActorCustomer, custID, conv.ConversationID, ids.NewID(), "税号是 91110108MA001234XY", nil)
	if err != nil {
		t.Fatalf("SendMessage 2: %v", err)
	}
	close(secondSent)

	// 在 1.5 秒内（远小于 10 秒 OutboxPollMillis）应通过原地 Relay 完成第二轮合并回复落库
	var aiReply model.IMMessage
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := env.DB.Where("source_generation_id = ?", *msg2.TurnGenerationID).First(&aiReply).Error; err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if aiReply.MessageID == "" {
		t.Fatal("expected instant in-lock relay to persist AI reply for generation 2 without waiting for 10s outbox poll")
	}

	// 验证第一轮 AgentTask 已标为 ABANDONED 且未产生孤儿 AI 消息
	var firstTask model.AgentTask
	if err := env.DB.Where("generation_id = ?", *msg1.TurnGenerationID).First(&firstTask).Error; err != nil {
		t.Fatalf("load first task: %v", err)
	}
	if firstTask.Status != "ABANDONED" {
		t.Fatalf("expected preempted first task status ABANDONED, got %s", firstTask.Status)
	}
	var firstMsgCount int64
	env.DB.Model(&model.IMMessage{}).Where("source_generation_id = ?", *msg1.TurnGenerationID).Count(&firstMsgCount)
	if firstMsgCount != 0 {
		t.Fatalf("expected 0 persisted AI messages for preempted generation 1, got %d", firstMsgCount)
	}

	// 验证第二轮收到的提问自动聚合了连续两条客户消息
	mu.Lock()
	defer mu.Unlock()
	if len(seenQuestions) < 2 {
		t.Fatalf("expected 2 AI invocations (initial + relay), got %v", seenQuestions)
	}
	wantCoalesced := "我要申请开具专票；税号是 91110108MA001234XY"
	if seenQuestions[1] != wantCoalesced {
		t.Fatalf("expected coalesced follow-up question %q, got %q", wantCoalesced, seenQuestions[1])
	}
}
