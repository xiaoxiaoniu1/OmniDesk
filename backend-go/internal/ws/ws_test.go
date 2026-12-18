package ws_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

type stubVerifier struct {
	mu        sync.RWMutex
	customers map[string]*port.CustomerIdentity
	admins    map[string]*port.AdminIdentity
}

func newStubVerifier() *stubVerifier {
	return &stubVerifier{
		customers: make(map[string]*port.CustomerIdentity),
		admins:    make(map[string]*port.AdminIdentity),
	}
}

func (v *stubVerifier) VerifyCustomerAccessToken(_ context.Context, token string) (*port.CustomerIdentity, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if c, ok := v.customers[token]; ok {
		return c, nil
	}
	return nil, errors.New("unauthorized")
}

func (v *stubVerifier) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if a, ok := v.admins[token]; ok {
		return a, nil
	}
	return nil, errors.New("unauthorized")
}

type oneTimeTickets struct {
	mu      sync.Mutex
	tickets map[string]*ws.ConsumedTicket
}

func (t *oneTimeTickets) ConsumeTicket(_ context.Context, ticket string) (*ws.ConsumedTicket, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	item, ok := t.tickets[ticket]
	if !ok {
		return nil, errcode.Unauthorized("invalid ticket")
	}
	delete(t.tickets, ticket)
	return item, nil
}

type stubCommands struct {
	syncFn func(ctx context.Context, actorType, actorID, convID string, lastSeq int64, limit int) (*ws.SyncPage, error)
}

func (s *stubCommands) SendMessage(_ context.Context, actorType, actorID, convID, clientMsgID, content string, _ []string) (*ws.MessageWire, error) {
	c := clientMsgID
	return &ws.MessageWire{
		MessageID:      ids.NewID(),
		ConversationID: convID,
		Seq:            1,
		SenderType:     actorType,
		SenderID:       actorID,
		ClientMsgID:    &c,
		MessageType:    "TEXT",
		Content:        content,
		ServerTime:     time.Now().UnixMilli(),
	}, nil
}

func (s *stubCommands) SelectFAQ(_ context.Context, actorType, actorID, convID, clientMsgID, faqID string) (*ws.MessageWire, error) {
	c := clientMsgID
	f := faqID
	return &ws.MessageWire{
		MessageID:      ids.NewID(),
		ConversationID: convID,
		Seq:            2,
		SenderType:     actorType,
		SenderID:       actorID,
		ClientMsgID:    &c,
		FAQID:          &f,
		MessageType:    "TEXT",
		Content:        "FAQQuestion",
		ServerTime:     time.Now().UnixMilli(),
	}, nil
}

func (s *stubCommands) AddNote(_ context.Context, staffID, convID, content, _ string) (*ws.NoteWire, error) {
	return &ws.NoteWire{
		NoteID:         ids.NewID(),
		ConversationID: convID,
		StaffID:        staffID,
		Content:        content,
		ServerTime:     time.Now().UnixMilli(),
	}, nil
}

func (s *stubCommands) Sync(ctx context.Context, actorType, actorID, convID string, lastSeq int64, limit int) (*ws.SyncPage, error) {
	if s.syncFn != nil {
		return s.syncFn(ctx, actorType, actorID, convID, lastSeq, limit)
	}
	return &ws.SyncPage{Watermark: lastSeq}, nil
}

func (s *stubCommands) MarkRead(_ context.Context, _, _, _ string, readSeq int64) (int64, error) {
	return readSeq, nil
}

func (s *stubCommands) AckDelivered(_ context.Context, _, _, _, _ string, deliveredSeq int64) (int64, error) {
	return deliveredSeq, nil
}

func TestHandshakePreUpgradeRejectAndMultiTabDelivery(t *testing.T) {
	env := testutil.NewEnv(t)
	cfg := &config.Config{
		Server: config.ServerConfig{CrossOrigin: "*"},
		IM: config.IMConfig{
			SendPermitsPerSecond: 2,
			SessionTTLSeconds:    90,
		},
	}

	verifier := newStubVerifier()
	custID := ids.NewID()
	staffID := ids.NewID()
	custToken := "cust_tok_1"
	staffToken := "staff_tok_1"
	verifier.customers[custToken] = &port.CustomerIdentity{UserID: custID, Username: "alice"}
	verifier.admins[staffToken] = &port.AdminIdentity{UserID: staffID, Email: "agent@example.com"}

	t1 := ids.NewID()
	t2 := ids.NewID()
	tStaff := ids.NewID()
	tickets := &oneTimeTickets{
		tickets: map[string]*ws.ConsumedTicket{
			t1: {
				ActorType:       port.ActorCustomer,
				ActorID:         custID,
				AuthRef:         custToken,
				AuthExpiresAtMs: time.Now().Add(10 * time.Minute).UnixMilli(),
			},
			t2: {
				ActorType:       port.ActorCustomer,
				ActorID:         custID,
				AuthRef:         custToken,
				AuthExpiresAtMs: time.Now().Add(10 * time.Minute).UnixMilli(),
			},
			tStaff: {
				ActorType:       port.ActorStaff,
				ActorID:         staffID,
				AuthRef:         staffToken,
				AuthExpiresAtMs: time.Now().Add(10 * time.Minute).UnixMilli(),
			},
		},
	}

	reg := ws.NewRegistry(cfg, env.RDB, verifier)
	defer reg.CloseAll()
	cmds := &stubCommands{}
	srv := ws.NewServer(cfg, verifier, tickets, cmds, reg)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/im"

	// 1. 无效票据在升级前直接返回 HTTP 401
	_, resp, err := websocket.DefaultDialer.Dial(wsBase+"?ticket=invalid_ticket_value", nil)
	if err == nil {
		t.Fatalf("expected handshake error for invalid ticket")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected HTTP 401 before upgrade, got %v", resp)
	}

	// 2. 合法票据成功升级，二次复用同一张票据返回 HTTP 401
	cConn1, _, err := websocket.DefaultDialer.Dial(wsBase+"?ticket="+t1, nil)
	if err != nil {
		t.Fatalf("dial customer tab1: %v", err)
	}
	defer cConn1.Close()

	_, respReuse, err := websocket.DefaultDialer.Dial(wsBase+"?ticket="+t1, nil)
	if err == nil || respReuse == nil || respReuse.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected HTTP 401 on reused ticket, got resp=%v err=%v", respReuse, err)
	}

	// 3. 客户第二标签页与坐席连接成功升级，验证 Redis 在线路由与多标签页扇出
	cConn2, _, err := websocket.DefaultDialer.Dial(wsBase+"?ticket="+t2, nil)
	if err != nil {
		t.Fatalf("dial customer tab2: %v", err)
	}
	defer cConn2.Close()

	sConn, _, err := websocket.DefaultDialer.Dial(wsBase+"?ticket="+tStaff, nil)
	if err != nil {
		t.Fatalf("dial staff: %v", err)
	}
	defer sConn.Close()

	ctx := context.Background()
	if !reg.IsStaffOnline(ctx, staffID) {
		t.Fatalf("expected staff to be online in registry & redis route")
	}
	onlineIDs := reg.OnlineStaffIDs(ctx)
	if len(onlineIDs) != 1 || onlineIDs[0] != staffID {
		t.Fatalf("unexpected online staff ids: %v", onlineIDs)
	}

	// 4. PushToCustomer 推流式分片到客户的全部两个标签页
	convID := ids.NewID()
	genID := ids.NewID()
	deltaFrame := ws.BuildAIMessageDelta(convID, genID, 1, "正在检索…", "您好").Marshal()
	if err := reg.PushToCustomer(ctx, custID, deltaFrame); err != nil {
		t.Fatalf("PushToCustomer: %v", err)
	}

	for idx, conn := range []*websocket.Conn{cConn1, cConn2} {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("tab %d read delta: %v", idx+1, err)
		}
		var ev ws.EventEnvelope
		if err := json.Unmarshal(data, &ev); err != nil || ev.Type != ws.EventAIMessageDelta {
			t.Fatalf("tab %d unexpected event: %s", idx+1, string(data))
		}
	}

	// 5. 测试限流（SendPermitsPerSecond = 2）：连续快速发 3 条 message.send，第 3 条返回 error 帧
	for i := 0; i < 3; i++ {
		cmd := map[string]any{
			"type":            ws.EventMessageSend,
			"request_id":      ids.NewID(),
			"conversation_id": convID,
			"payload": map[string]any{
				"client_msg_id": ids.NewID(),
				"content":       "hello",
			},
		}
		b, _ := json.Marshal(cmd)
		if err := cConn1.WriteMessage(websocket.TextMessage, b); err != nil {
			t.Fatalf("write message %d: %v", i, err)
		}
	}

	gotRateErr := false
	for i := 0; i < 3; i++ {
		_ = cConn1.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, data, err := cConn1.ReadMessage()
		if err != nil {
			t.Fatalf("read reply %d: %v", i, err)
		}
		var ev ws.EventEnvelope
		_ = json.Unmarshal(data, &ev)
		if ev.Type == ws.EventError {
			gotRateErr = true
		}
	}
	if !gotRateErr {
		t.Fatalf("expected token bucket rate limit error on burst send")
	}
}

func TestSyncBufferAndSkipSessionID(t *testing.T) {
	env := testutil.NewEnv(t)
	cfg := &config.Config{
		Server: config.ServerConfig{CrossOrigin: "*"},
		IM:     config.IMConfig{SendPermitsPerSecond: 20},
	}
	verifier := newStubVerifier()
	staffID := ids.NewID()
	staffTok := "staff_sync_tok"
	verifier.admins[staffTok] = &port.AdminIdentity{UserID: staffID, Email: "s@example.com"}

	tA := ids.NewID()
	tB := ids.NewID()
	tickets := &oneTimeTickets{
		tickets: map[string]*ws.ConsumedTicket{
			tA: {ActorType: port.ActorStaff, ActorID: staffID, AuthRef: staffTok, AuthExpiresAtMs: time.Now().Add(time.Hour).UnixMilli()},
			tB: {ActorType: port.ActorStaff, ActorID: staffID, AuthRef: staffTok, AuthExpiresAtMs: time.Now().Add(time.Hour).UnixMilli()},
		},
	}

	reg := ws.NewRegistry(cfg, env.RDB, verifier)
	defer reg.CloseAll()

	convID := ids.NewID()
	syncEntered := make(chan struct{})
	syncProceed := make(chan struct{})

	cmds := &stubCommands{
		syncFn: func(_ context.Context, _, _, cID string, lastSeq int64, _ int) (*ws.SyncPage, error) {
			close(syncEntered)
			<-syncProceed
			return &ws.SyncPage{
				Watermark: 2,
				Messages: []ws.MessageWire{
					{MessageID: ids.NewID(), ConversationID: cID, Seq: 1, SenderType: "CUSTOMER", SenderID: "c1", MessageType: "TEXT", Content: "m1", ServerTime: 100},
					{MessageID: ids.NewID(), ConversationID: cID, Seq: 2, SenderType: "AI", SenderID: "ai", MessageType: "TEXT", Content: "m2", ServerTime: 200},
				},
			}, nil
		},
	}

	srv := ws.NewServer(cfg, verifier, tickets, cmds, reg)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/im"

	connA, _, err := websocket.DefaultDialer.Dial(wsBase+"?ticket="+tA, nil)
	if err != nil {
		t.Fatalf("dial A: %v", err)
	}
	defer connA.Close()

	connB, _, err := websocket.DefaultDialer.Dial(wsBase+"?ticket="+tB, nil)
	if err != nil {
		t.Fatalf("dial B: %v", err)
	}
	defer connB.Close()

	// 发起 conversation.sync，并在读库中途投递 seq=2（应去重）和 seq=3（应在历史后有序刷出）
	syncReq, _ := json.Marshal(map[string]any{
		"type":            ws.EventConversationSync,
		"request_id":      "req_sync_gap",
		"conversation_id": convID,
		"payload":         map[string]any{"last_received_seq": 0},
	})
	_ = connA.WriteMessage(websocket.TextMessage, syncReq)

	<-syncEntered
	for _, seq := range []int64{2, 3} {
		frame := ws.BuildMessageCreated(ws.MessageWire{
			MessageID:      ids.NewID(),
			ConversationID: convID,
			Seq:            seq,
			SenderType:     "CUSTOMER",
			SenderID:       "c1",
			MessageType:    "TEXT",
			Content:        "live",
			ServerTime:     300,
		}).WithNewEventID().Marshal()
		_ = reg.DeliverToAudience(context.Background(), port.AudienceDelivery{
			Audience:        ws.AudienceAssigned,
			ConversationID:  convID,
			AssignedStaffID: staffID,
			FrameJSON:       frame,
		})
	}
	close(syncProceed)

	var gotSeqs []int64
	for {
		_ = connA.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, raw, err := connA.ReadMessage()
		if err != nil {
			t.Fatalf("read sync sequence: %v", err)
		}
		var ev ws.EventEnvelope
		_ = json.Unmarshal(raw, &ev)
		if ev.Type == ws.EventMessageCreated {
			if f, ok := ev.Payload["seq"].(float64); ok {
				gotSeqs = append(gotSeqs, int64(f))
			}
		} else if ev.Type == ws.EventConversationSyncComplete {
			break
		}
	}
	if len(gotSeqs) != 3 || gotSeqs[0] != 1 || gotSeqs[1] != 2 || gotSeqs[2] != 3 {
		t.Fatalf("expected gap-free ordered seqs [1,2,3], got %v", gotSeqs)
	}
}
