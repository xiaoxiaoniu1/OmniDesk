package ws

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func testConnection(reg *Registry, role, id string) *Connection {
	return newConnection(nil, &ConsumedTicket{
		ActorType: role, ActorID: id, AuthExpiresAtMs: time.Now().Add(time.Hour).UnixMilli(),
	}, nil, reg, nil)
}

func TestRouteLeaseOwnership(t *testing.T) {
	env := testutil.NewEnv(t)
	ctx := context.Background()
	reg := NewRegistry(nil, env.RDB, nil)
	old := testConnection(reg, port.ActorStaff, "a")
	newer := testConnection(reg, port.ActorStaff, "a")
	newer.sessionID = old.sessionID
	reg.Register(ctx, old)
	reg.Register(ctx, newer)
	env.MiniRedis.FastForward(30 * time.Second)
	key := routeSessionPref + old.sessionID
	due := env.MiniRedis.TTL(key)
	reg.RefreshRoute(ctx, old)
	if env.MiniRedis.TTL(key) != due {
		t.Fatal("stale lease renewed its replacement")
	}
	reg.Unregister(ctx, old)
	remote := NewRegistry(nil, env.RDB, nil)
	if !remote.IsStaffOnline(ctx, "a") || !reg.IsStaffOnline(ctx, "a") {
		t.Fatal("stale unregister removed the new route or its actor membership")
	}
	env.MiniRedis.FastForward(2 * time.Minute)
	reg.RefreshRoute(ctx, newer)
	if !remote.IsStaffOnline(ctx, "a") {
		t.Fatal("expired route was not restored")
	}
	reg.Unregister(ctx, newer)
	reg.RefreshRoute(ctx, newer)
	if remote.IsStaffOnline(ctx, "a") {
		t.Fatal("late heartbeat resurrected an unregistered lease")
	}
}

func TestParseOutboxPreservesNumbers(t *testing.T) {
	payload := `{"event":{"type":"message.created","conversation_id":"c","payload":{"seq":9007199254740993,"card":{"work_orders":[{"work_order_id":9007199254740995}]}}}}`
	_, id, frame, err := ParseOutboxPayload("event", payload)
	if err != nil || id != "c" || !strings.Contains(string(frame), "9007199254740993") || !strings.Contains(string(frame), "9007199254740995") {
		t.Fatalf("parse outbox: id=%q frame=%s err=%v", id, frame, err)
	}
	if _, _, _, err := ParseOutboxPayload("event", `{"event":null}`); err == nil {
		t.Fatal("null event should be rejected")
	}
}

func TestConcurrentRegistryShutdown(t *testing.T) {
	reg := NewRegistry(nil, nil, nil)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn := testConnection(reg, port.ActorStaff, "a")
			reg.Register(ctx, conn)
			_ = reg.DeliverToAudience(ctx, port.AudienceDelivery{
				Audience: AudienceCustomerAllStaff, FrameJSON: json.RawMessage(`{}`),
			})
			conn.Close()
			conn.Close()
		}()
	}
	reg.CloseAll()
	wg.Wait()
	if reg.IsStaffOnline(ctx, "a") || len(reg.OnlineStaffIDs(ctx)) != 0 {
		t.Fatal("closed connections still registered")
	}
}

func TestSyncFanoutOrderingAndOwnership(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry(nil, nil, nil)
	defer reg.CloseAll()
	customer := testConnection(reg, port.ActorCustomer, "one")
	skipped := testConnection(reg, port.ActorStaff, "two")
	staff := testConnection(reg, port.ActorStaff, "two")
	for _, c := range []*Connection{customer, skipped, staff} {
		reg.Register(ctx, c)
	}
	customer.BeginSync("conv")
	delta := BuildAIMessageDelta("conv", "g", 2, "thinking", "draft").Marshal()
	if err := reg.PushToCustomer(ctx, "one", delta); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []int64{4, 2, 3} {
		raw := BuildMessageCreated(MessageWire{ConversationID: "conv", Seq: seq}).Marshal()
		err := reg.DeliverToAudience(ctx, port.AudienceDelivery{
			Audience: AudienceCustomerAllStaff, ConversationID: "conv", CustomerID: "one",
			AssignedStaffID: "two", SkipSessionID: skipped.sessionID, FrameJSON: raw,
		})
		if err != nil {
			t.Fatal(err)
		}
		clear(raw)
	}
	customer.completeSync("conv", 2, BuildSyncComplete("r", "conv", 2, 2, false).Marshal())
	if len(staff.sendCh) != 3 || len(skipped.sendCh) != 0 || len(customer.sendCh) != 3 {
		t.Fatalf("fanout counts staff=%d skipped=%d customer=%d", len(staff.sendCh), len(skipped.sendCh), len(customer.sendCh))
	}
	for _, seq := range []int64{3, 4} {
		kind, got, ok := extractFrameTypeAndSeq((<-customer.sendCh).data)
		if !ok || kind != EventMessageCreated || got != seq {
			t.Fatalf("expected seq %d, got %q seq=%d", seq, kind, got)
		}
	}
	if kind, _, _ := extractFrameTypeAndSeq((<-customer.sendCh).data); kind != EventConversationSyncComplete {
		t.Fatalf("unexpected final frame %q", kind)
	}
}

type waitingCommand struct {
	CommandHandler
	entered chan struct{}
}

func (w waitingCommand) MarkRead(ctx context.Context, _, _, _ string, _ int64) (int64, error) {
	close(w.entered)
	<-ctx.Done()
	return 0, ctx.Err()
}

func TestCloseCancelsCommandAndSlowConsumer(t *testing.T) {
	conn := testConnection(nil, port.ActorCustomer, "one")
	defer conn.Close()
	entered := make(chan struct{})
	conn.commands = waitingCommand{entered: entered}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		conn.commandLoop()
	}()
	conn.cmdCh <- []byte(`{"type":"conversation.read","conversation_id":"c","request_id":"r","payload":{"read_seq":1}}`)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("command did not start")
	}
	for range sendQueueCapacity + 1 {
		conn.Send([]byte("{}"))
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("full write queue did not cancel active command")
	}
}

func TestSyncBufferOverflowOnce(t *testing.T) {
	conn := testConnection(nil, port.ActorCustomer, "one")
	defer conn.Close()
	conn.maxPendingSyncEvts = 1
	conn.BeginSync("c")
	for range 3 {
		conn.Offer("c", []byte(`{"payload":{"seq":2}}`))
	}
	if _, ok := conn.FinishSync("c", 0); ok || len(conn.sendCh) != 1 {
		t.Fatal("overflow must suppress completion and report one error")
	}
}

func TestServerShutdownWaitsForHandlers(t *testing.T) {
	s := NewServer(nil, nil, nil, nil, nil)
	if !s.beginHandler() {
		t.Fatal("new server refused handler")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Shutdown(ctx); err != context.Canceled {
		t.Fatalf("shutdown while handler running: %v", err)
	}
	if s.beginHandler() {
		t.Fatal("admitted handler during shutdown")
	}
	s.endHandler()
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}
