package im_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/eventbus"
	imhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

type e2eAuthVerifier struct {
	customers map[string]*port.CustomerIdentity
	admins    map[string]*port.AdminIdentity
}

func (v *e2eAuthVerifier) VerifyCustomerAccessToken(_ context.Context, token string) (*port.CustomerIdentity, error) {
	if c, ok := v.customers[token]; ok {
		return c, nil
	}
	return nil, errors.New("invalid customer token")
}

func (v *e2eAuthVerifier) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	if a, ok := v.admins[token]; ok {
		return a, nil
	}
	return nil, errors.New("invalid admin token")
}

type e2eAIEngine struct{}

func (e *e2eAIEngine) Health(_ context.Context) (*aiv1.HealthResponse, error) {
	return &aiv1.HealthResponse{Ok: true}, nil
}
func (e *e2eAIEngine) StreamAgentReply(_ context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error {
	_ = onEvent(&aiv1.AgentReplyEvent{
		Payload: &aiv1.AgentReplyEvent_Delta{
			Delta: &aiv1.StreamDelta{
				ChunkSeq:            1,
				CumulativeReasoning: "正在查询审批文档…",
				CumulativeText:      "您可以在审批后台",
			},
		},
	})
	return onEvent(&aiv1.AgentReplyEvent{
		Payload: &aiv1.AgentReplyEvent_Final{
			Final: &aiv1.FinalReplyResult{
				Content:       "您可以在审批后台设置多级审批流，针对：" + req.GetUserQuestion(),
				AiReplyStatus: "GENERATED",
			},
		},
	})
}
func (e *e2eAIEngine) ListKnowledgeDocuments(_ context.Context, _ *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error) {
	return nil, nil
}
func (e *e2eAIEngine) GetKnowledgeDocument(_ context.Context, _ string) (*aiv1.KnowledgeDocumentDetail, error) {
	return nil, nil
}
func (e *e2eAIEngine) SaveKnowledgeDocument(_ context.Context, _ *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error) {
	return nil, nil
}
func (e *e2eAIEngine) TriggerKnowledgeRefresh(_ context.Context, _ string, _ bool) (*aiv1.KnowledgeRefreshStatus, error) {
	return nil, nil
}
func (e *e2eAIEngine) GetKnowledgeRefreshStatus(_ context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
	return nil, nil
}
func (e *e2eAIEngine) SearchKnowledge(_ context.Context, _ *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error) {
	return nil, nil
}
func (e *e2eAIEngine) ScoreRagBatch(_ context.Context, _ *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	return nil, nil
}

type e2eEvalRecorder struct {
	mu        sync.Mutex
	feedbacks map[string]string
}

func (r *e2eEvalRecorder) RecordTrace(_ context.Context, _ port.EvalTraceInput) error { return nil }
func (r *e2eEvalRecorder) UpdateFeedbackByAIMessage(_ context.Context, msgID, fb string) error {
	r.mu.Lock()
	if r.feedbacks == nil {
		r.feedbacks = make(map[string]string)
	}
	r.feedbacks[msgID] = fb
	r.mu.Unlock()
	return nil
}

func doJSONRequest(t *testing.T, baseURL, method, path, token string, reqBody any, outData any) int {
	t.Helper()
	var bodyReader *bytes.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		bodyReader = bytes.NewReader(b)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, baseURL+path, bodyReader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	var env struct {
		Code string          `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode response %s %s: %v", method, path, err)
	}
	if resp.StatusCode == http.StatusOK && env.Code == "0000" && outData != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, outData); err != nil {
			t.Fatalf("unmarshal data %s %s: %v (raw=%s)", method, path, err, string(env.Data))
		}
	}
	return resp.StatusCode
}

func readWSUntilType(t *testing.T, conn *websocket.Conn, wantTypes ...string) ws.EventEnvelope {
	t.Helper()
	wantSet := make(map[string]bool, len(wantTypes))
	for _, wt := range wantTypes {
		wantSet[wt] = true
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ws read waiting for %v: %v", wantTypes, err)
		}
		var ev ws.EventEnvelope
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("ws unmarshal: %v", err)
		}
		if wantSet[ev.Type] {
			return ev
		}
	}
	t.Fatalf("timed out waiting for ws event %v", wantTypes)
	return ws.EventEnvelope{}
}

func TestEndToEndHTTPAndWebSocketFullFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	env := testutil.NewEnv(t)
	sqlDB, _ := env.DB.DB()
	sqlDB.SetMaxOpenConns(1)

	cfg := &config.Config{
		Server: config.ServerConfig{CrossOrigin: "*"},
		Kafka:  config.KafkaConfig{Enabled: false},
		IM: config.IMConfig{
			OutboxPollMillis:     40,
			SendPermitsPerSecond: 20,
			HistoryPageSize:      50,
			Assign: config.IMAssignConfig{
				Enabled:      true,
				LeaseSeconds: 10,
				SweepBatch:   20,
			},
		},
	}

	custID := ids.NewID()
	staffID := ids.NewID()
	now := time.Now()
	_ = env.DB.Create(&model.CustomerUser{
		UserID: custID, Username: "bob", Nickname: "Bob", Status: 1, CreateTime: now, UpdateTime: now,
	}).Error
	_ = env.DB.Create(&model.AdminUser{
		UserID: staffID, Email: "staff@example.com", Nickname: "金牌坐席小王", Status: 1, CreateTime: now, UpdateTime: now,
	}).Error
	_ = env.DB.Create(&model.FAQItem{
		FAQID: ids.NewID(), Product: "审批", Question: "审批人休假怎么办？", AnswerShort: "可设置审批代理人。", Status: "ENABLED", Priority: 5, CreatedAt: now, UpdatedAt: now,
	}).Error

	custToken := "tok_customer_bob"
	staffToken := "tok_admin_wang"
	verifier := &e2eAuthVerifier{
		customers: map[string]*port.CustomerIdentity{
			custToken: {UserID: custID, Username: "bob", Nickname: "Bob"},
		},
		admins: map[string]*port.AdminIdentity{
			staffToken: {UserID: staffID, Email: "staff@example.com", Nickname: "金牌坐席小王"},
		},
	}

	signer := kodo.NewSigner(cfg.Kodo)
	evalRec := &e2eEvalRecorder{}
	wsRegistry := ws.NewRegistry(cfg, env.RDB, verifier)
	defer wsRegistry.CloseAll()

	bus := eventbus.NewBus(cfg, env.DB, env.RDB, signer, wsRegistry, nil, &e2eAIEngine{}, nil, evalRec)
	bundle := imservice.NewBundle(cfg, env.DB, env.RDB, signer, verifier, nil, nil, bus, wsRegistry, evalRec)
	bus.SetHandoffPort(bundle.Handoff)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Start(ctx)
	defer bus.Stop()

	// 启动 Gin HTTP 测试服务与 WS 网关测试服务
	router := gin.New()
	router.Use(middleware.TraceAndRecovery(), middleware.CORS("*"))
	handler := imhandler.NewHandlerFromBundle(verifier, bundle)
	handler.RegisterRoutes(router)
	httpSrv := httptest.NewServer(router)
	defer httpSrv.Close()

	wsSrv := ws.NewServer(cfg, verifier, bundle.Tickets, bundle.Chat, wsRegistry)
	wsHTTP := httptest.NewServer(wsSrv.Handler())
	defer wsHTTP.Close()
	wsBase := "ws" + strings.TrimPrefix(wsHTTP.URL, "http") + "/ws/im"

	// 1. 未带 Token 访问返回 HTTP 401
	if code := doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/client/im/conversation", "", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", code)
	}

	// 2. 客户打开会话 + 拉取 FAQ 建议与搜索 + 签发 WS Ticket 并建连
	var conv imservice.ConversationDTO
	if code := doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/client/im/conversation", custToken, nil, &conv); code != http.StatusOK {
		t.Fatalf("open conversation status=%d", code)
	}
	if conv.ConversationID == "" {
		t.Fatalf("empty conversation_id")
	}

	var faqSuggs []imservice.FAQSuggestionDTO
	doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/client/im/conversations/"+conv.ConversationID+"/faq-suggestions", custToken, nil, &faqSuggs)
	if len(faqSuggs) != 1 {
		t.Fatalf("expected 1 faq suggestion, got %d", len(faqSuggs))
	}

	var faqSearch []imservice.FAQSuggestionDTO
	doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/client/im/conversations/"+conv.ConversationID+"/faq-search?q=休假", custToken, nil, &faqSearch)
	if len(faqSearch) != 1 {
		t.Fatalf("expected 1 faq search hit, got %d", len(faqSearch))
	}

	var custTicket imservice.WsTicketDTO
	doJSONRequest(t, httpSrv.URL, http.MethodPost, "/api/client/im/ws-ticket", custToken, nil, &custTicket)
	custWS, _, err := websocket.DefaultDialer.Dial(wsBase+"?ticket="+custTicket.Ticket, nil)
	if err != nil {
		t.Fatalf("dial customer ws: %v", err)
	}
	defer custWS.Close()

	// 3. 客户通过 WS 发送消息 -> 收到 message.accepted + ai.message.delta + message.created + ai.message.finish
	sendCmd := map[string]any{
		"type":            ws.EventMessageSend,
		"request_id":      "req_cust_1",
		"conversation_id": conv.ConversationID,
		"payload": map[string]any{
			"client_msg_id": "cmsg_customer_0001",
			"content":       "如何配置多级审批？",
		},
	}
	rawCmd, _ := json.Marshal(sendCmd)
	if err := custWS.WriteMessage(websocket.TextMessage, rawCmd); err != nil {
		t.Fatalf("write cust message.send: %v", err)
	}

	var gotAccepted, gotDelta, gotFinish bool
	var aiReplyMessageID string
	for !(gotAccepted && gotDelta && gotFinish && aiReplyMessageID != "") {
		ev := readWSUntilType(t, custWS,
			ws.EventMessageAccepted,
			ws.EventAIMessageDelta,
			ws.EventMessageCreated,
			ws.EventAIMessageFinish,
		)
		switch ev.Type {
		case ws.EventMessageAccepted:
			gotAccepted = true
		case ws.EventAIMessageDelta:
			gotDelta = true
		case ws.EventMessageCreated:
			if st, _ := ev.Payload["sender_type"].(string); st == imservice.SenderAI {
				aiReplyMessageID, _ = ev.Payload["message_id"].(string)
			}
		case ws.EventAIMessageFinish:
			gotFinish = true
		}
	}

	// 4. 客户对生成的 AI 回复点赞（UP）-> 验证 EvalTraceRecorder 收到反馈
	var savedFB string
	doJSONRequest(t, httpSrv.URL, http.MethodPost,
		"/api/client/im/conversations/"+conv.ConversationID+"/messages/"+aiReplyMessageID+"/feedback",
		custToken, map[string]string{"value": "UP"}, &savedFB)
	if savedFB != "UP" {
		t.Fatalf("expected feedback UP, got %q", savedFB)
	}
	evalRec.mu.Lock()
	recordedFB := evalRec.feedbacks[aiReplyMessageID]
	evalRec.mu.Unlock()
	if recordedFB != "UP" {
		t.Fatalf("expected eval trace feedback UP, got %q", recordedFB)
	}

	// 5. 坐席切换 AVAILABLE 状态并连接 WS -> 客户转人工 -> 自动分配或坐席接入 -> 双向实时消息 + 备注 + 序号缺口同步补齐
	var stDTO imservice.StaffStatusDTO
	doJSONRequest(t, httpSrv.URL, http.MethodPut, "/api/admin/im/staff/status", staffToken, map[string]string{"status": "AVAILABLE"}, &stDTO)
	if stDTO.Status != "AVAILABLE" {
		t.Fatalf("expected staff AVAILABLE, got %+v", stDTO)
	}

	var staffTicket imservice.WsTicketDTO
	doJSONRequest(t, httpSrv.URL, http.MethodPost, "/api/admin/im/ws-ticket", staffToken, nil, &staffTicket)
	staffWS, _, err := websocket.DefaultDialer.Dial(wsBase+"?ticket="+staffTicket.Ticket, nil)
	if err != nil {
		t.Fatalf("dial staff ws: %v", err)
	}
	defer staffWS.Close()

	var overviews []imservice.StaffOverviewDTO
	doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/admin/im/staff", staffToken, nil, &overviews)
	if len(overviews) != 1 || !overviews[0].Online || !overviews[0].Assignable {
		t.Fatalf("expected staff online & assignable, got %+v", overviews)
	}

	// 客户请求转人工，触发自动分配给在线坐席
	var transferredConv imservice.ConversationDTO
	doJSONRequest(t, httpSrv.URL, http.MethodPost, "/api/client/im/conversations/"+conv.ConversationID+"/transfer", custToken, nil, &transferredConv)
	if transferredConv.Mode != imservice.ModeQueueing {
		t.Fatalf("expected QUEUEING after transfer, got %s", transferredConv.Mode)
	}

	assigned, err := bundle.Assign.DistributeOnce(ctx)
	if err != nil || !assigned {
		t.Fatalf("expected auto-assign to online staff, assigned=%v err=%v", assigned, err)
	}

	// 等待客户收到 HUMAN_AGENT 的 conversation.updated
	for {
		ev := readWSUntilType(t, custWS, ws.EventConversationUpdated)
		if m, _ := ev.Payload["mode"].(string); m == imservice.ModeHumanAgent {
			break
		}
	}

	// 坐席通过 WS 发消息给客户，并添加内部备注
	staffSend, _ := json.Marshal(map[string]any{
		"type":            ws.EventMessageSend,
		"request_id":      "req_staff_msg_1",
		"conversation_id": conv.ConversationID,
		"payload": map[string]any{
			"client_msg_id": "cmsg_staff_0001",
			"content":       "您好，我是小王，很高兴为您服务！",
		},
	})
	if err := staffWS.WriteMessage(websocket.TextMessage, staffSend); err != nil {
		t.Fatalf("staff write message.send: %v", err)
	}

	// 客户实时收到坐席发来的 message.created
	var staffMsgSeq int64
	for {
		ev := readWSUntilType(t, custWS, ws.EventMessageCreated)
		if st, _ := ev.Payload["sender_type"].(string); st == imservice.SenderStaff {
			if f, ok := ev.Payload["seq"].(float64); ok {
				staffMsgSeq = int64(f)
			}
			break
		}
	}
	if staffMsgSeq <= 0 {
		t.Fatalf("expected valid seq on staff message")
	}

	// 坐席写内部备注
	noteCmd, _ := json.Marshal(map[string]any{
		"type":            ws.EventStaffNoteAdd,
		"request_id":      "req_staff_note_1",
		"conversation_id": conv.ConversationID,
		"payload": map[string]any{
			"content": "客户咨询多级审批配置细节",
		},
	})
	_ = staffWS.WriteMessage(websocket.TextMessage, noteCmd)
	readWSUntilType(t, staffWS, ws.EventStaffNoteCreated)

	var notes []imservice.NoteDTO
	doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/admin/im/conversations/"+conv.ConversationID+"/notes", staffToken, nil, &notes)
	if len(notes) != 1 || notes[0].Content != "客户咨询多级审批配置细节" {
		t.Fatalf("expected 1 note via admin HTTP, got %+v", notes)
	}

	// 6. 测试断线重连后的 seq 缺口同步补齐（conversation.sync from last_received_seq = staffMsgSeq - 2）
	syncFrom := staffMsgSeq - 2
	if syncFrom < 0 {
		syncFrom = 0
	}
	syncCmd, _ := json.Marshal(map[string]any{
		"type":            ws.EventConversationSync,
		"request_id":      "req_sync_1",
		"conversation_id": conv.ConversationID,
		"payload": map[string]any{
			"last_received_seq": syncFrom,
		},
	})
	_ = custWS.WriteMessage(websocket.TextMessage, syncCmd)

	var syncedCount int
	for {
		ev := readWSUntilType(t, custWS, ws.EventMessageCreated, ws.EventConversationSyncComplete)
		if ev.Type == ws.EventMessageCreated {
			syncedCount++
		} else if ev.Type == ws.EventConversationSyncComplete {
			wm, _ := ev.Payload["watermark"].(float64)
			if int64(wm) < staffMsgSeq {
				t.Fatalf("expected watermark >= %d, got %v", staffMsgSeq, wm)
			}
			break
		}
	}
	if syncedCount < 2 {
		t.Fatalf("expected >= 2 gap messages recovered during conversation.sync, got %d", syncedCount)
	}

	// 7. 核验管理端咨询目录（consultations / sessions / ai-sessions）与结束会话（close）
	var consults []imservice.ConsultationListItemDTO
	doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/admin/im/consultations", staffToken, nil, &consults)
	if len(consults) != 1 || consults[0].SessionCount < 2 {
		t.Fatalf("expected 1 consultation with >=2 sessions, got %+v", consults)
	}

	var humanSessions []imservice.SessionListItemDTO
	doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/admin/im/sessions", staffToken, nil, &humanSessions)
	if len(humanSessions) != 1 {
		t.Fatalf("expected 1 human session, got %+v", humanSessions)
	}

	var aiSessions []imservice.SessionListItemDTO
	doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/admin/im/ai-sessions", staffToken, nil, &aiSessions)
	if len(aiSessions) != 1 {
		t.Fatalf("expected 1 ai session, got %+v", aiSessions)
	}

	var closedAdminConv imservice.AdminConversationDTO
	doJSONRequest(t, httpSrv.URL, http.MethodPost, "/api/admin/im/conversations/"+conv.ConversationID+"/close", staffToken, nil, &closedAdminConv)
	if closedAdminConv.Mode != imservice.ModeClosed {
		t.Fatalf("expected CLOSED after admin close, got %s", closedAdminConv.Mode)
	}

	// 8. 核验附件 HTTP 接口（initiate -> complete -> client url -> admin url）与客服配置 HTTP 接口
	var upGrant imservice.AttachmentUploadDTO
	if code := doJSONRequest(t, httpSrv.URL, http.MethodPost,
		"/api/client/im/conversations/"+conv.ConversationID+"/attachments",
		custToken, map[string]any{"name": "demo.jpg", "mime": "image/jpeg", "size": 1024}, &upGrant); code != http.StatusOK || upGrant.ID == "" {
		t.Fatalf("initiate attachment failed: code=%d grant=%+v", code, upGrant)
	}

	var compAtt imservice.AttachmentDTO
	if code := doJSONRequest(t, httpSrv.URL, http.MethodPost,
		"/api/client/im/attachments/"+upGrant.ID+"/complete",
		custToken, nil, &compAtt); code != http.StatusOK || compAtt.ID != upGrant.ID {
		t.Fatalf("complete attachment failed: code=%d att=%+v", code, compAtt)
	}

	var clientAttURL string
	if code := doJSONRequest(t, httpSrv.URL, http.MethodGet,
		"/api/client/im/attachments/"+upGrant.ID+"/url",
		custToken, nil, &clientAttURL); code != http.StatusOK || clientAttURL == "" {
		t.Fatalf("client get attachment url failed: code=%d url=%q", code, clientAttURL)
	}

	var staffConfigs []imservice.StaffConfigDTO
	doJSONRequest(t, httpSrv.URL, http.MethodGet, "/api/admin/im/staff/configs", staffToken, nil, &staffConfigs)
	if len(staffConfigs) != 1 {
		t.Fatalf("expected 1 staff config, got %d", len(staffConfigs))
	}

	var savedCfg imservice.StaffConfigDTO
	doJSONRequest(t, httpSrv.URL, http.MethodPut, "/api/admin/im/staff/configs/"+staffID, staffToken, map[string]any{
		"nickname":    "资深坐席小王",
		"priority":    50,
		"capacity":    8,
		"skill_group": "enterprise",
		"enabled":     true,
	}, &savedCfg)
	if savedCfg.Priority != 50 || savedCfg.Capacity != 8 || savedCfg.SkillGroup != "enterprise" {
		t.Fatalf("unexpected saved staff config: %+v", savedCfg)
	}
}
