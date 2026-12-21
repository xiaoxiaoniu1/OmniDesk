package im

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

type cursorSink struct {
	port.RealtimePort
	mu         sync.Mutex
	deliveries []port.AudienceDelivery
}

func (r *cursorSink) DeliverToAudience(_ context.Context, d port.AudienceDelivery) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deliveries = append(r.deliveries, d)
	return nil
}

func TestConcurrentCursorsAndRealtimeAudience(t *testing.T) {
	rt := &cursorSink{}
	env, b := newTestIM(t, rt)
	ctx := t.Context()
	q := queueCustomer(t, b, "buyer")
	conv := q.ConversationID
	if _, err := b.Handoff.StaffClaim(ctx, "staff", conv); err != nil {
		t.Fatal(err)
	}
	const top int64 = 1<<53 + 5
	if err := env.DB.Model(&model.IMConversation{}).Where("conversation_id = ?", conv).Update("next_seq", top+1).Error; err != nil {
		t.Fatal(err)
	}
	ack := func(seq int64) (int64, error) {
		return b.Chat.AckDelivered(ctx, "tab", SenderCustomer, "buyer", conv, seq)
	}
	read := func(seq int64) (int64, error) { return b.Chat.MarkRead(ctx, SenderStaff, "staff", conv, seq) }
	runTogether(24, func(i int) {
		requested := top - int64(i%4)
		for _, update := range []func(int64) (int64, error){ack, read} {
			if got, err := update(requested); err != nil || got < requested || got > top {
				t.Errorf("cursor=%d requested=%d err=%v", got, requested, err)
			}
		}
	})
	for _, seq := range []int64{top - 1, top, top + 1, 0} {
		for _, update := range []func(int64) (int64, error){ack, read} {
			if got, err := update(seq); err != nil || got != top {
				t.Fatalf("cursor regressed to %d: %v", got, err)
			}
		}
	}
	seen := map[string]map[int64]bool{ws.EventConversationRead: {}, ws.EventMessageDelivery: {}}
	for _, d := range rt.deliveries {
		if d.Audience != ws.AudienceCustomerAssigned || d.AssignedStaffID != "staff" || d.ConversationID != conv || d.CustomerID != "buyer" {
			t.Fatal("cursor routed to wrong audience")
		}
		var frame struct {
			Type    string `json:"type"`
			EventID string `json:"event_id"`
			Payload struct {
				Actor     string `json:"actor_type"`
				Read      int64  `json:"read_seq"`
				Delivered int64  `json:"delivered_seq"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(d.FrameJSON, &frame); err != nil || frame.EventID == "" {
			t.Fatalf("missing envelope: %v", err)
		}
		actor, seq := SenderStaff, frame.Payload.Read
		if frame.Type == ws.EventMessageDelivery {
			actor, seq = SenderCustomer, frame.Payload.Delivered
		}
		if frame.Payload.Actor != actor || seq <= 0 || seen[frame.Type] == nil || seen[frame.Type][seq] {
			t.Fatalf("bad or duplicate %s seq=%d", frame.Type, seq)
		}
		seen[frame.Type][seq] = true
	}
	for event, seqs := range seen {
		if !seqs[top] {
			t.Errorf("missing final %s", event)
		}
	}
	key := deliveredRedisPrefix + "tab:" + conv
	if ttl := env.MiniRedis.TTL(key); ttl != 90*time.Second {
		t.Fatalf("delivery TTL=%v", ttl)
	}
	env.MiniRedis.FastForward(91 * time.Second)
	if got, err := ack(1); err != nil || got != 1 {
		t.Fatalf("expired cursor=%d err=%v", got, err)
	}
}

func TestConversationViewsNotesAndDirectory(t *testing.T) {
	env, b := newTestIM(t, nil)
	ctx := t.Context()
	seedStaff(t, env.DB, "staff", 3)
	c := openChat(t, b, "buyer")
	id := c.ConversationID
	if _, err := b.Chat.SendMessage(ctx, SenderCustomer, "buyer", id, "customer1", "首问", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Handoff.CustomerTransfer(ctx, "buyer", id); err != nil {
		t.Fatal(err)
	}
	question, err := b.Chat.SendMessage(ctx, SenderCustomer, "buyer", id, "customer2", "追问", nil)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := b.Handoff.StaffClaim(ctx, "staff", id)
	if err != nil || claim.Title != "首问" || claim.CustomerPreview != "追问" || claim.UnreadCount != 2 || claim.LatestCustomerSeq != question.Seq || claim.LatestCustomerAt != question.ServerTime {
		t.Fatalf("claim summary=%+v err=%v", claim, err)
	}
	if _, err := b.Chat.MarkRead(ctx, SenderStaff, "staff", id, question.Seq-1); err != nil {
		t.Fatal(err)
	}
	reply, err := b.Chat.SendMessage(ctx, SenderStaff, "staff", id, "staff_msg", "答复", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Chat.MarkRead(ctx, SenderCustomer, "buyer", id, reply.Seq); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"备注一", "备注二"} {
		if _, err := b.Chat.AddNote(ctx, "staff", id, body, "tab_1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Chat.AddNote(ctx, "other", id, "备注", "tab_2"); err == nil {
		t.Fatal("unassigned staff added note")
	}
	var ev model.IMOutbox
	if err := env.DB.Last(&ev).Error; err != nil {
		t.Fatal(err)
	}
	payload, _, _, err := ws.ParseOutboxPayload(ev.EventID, ev.PayloadJSON)
	if err != nil || payload.SkipSessionID != "tab_1" || payload.Audience != ws.AudienceAssigned || payload.Seq != nil || payload.AssignedStaffID != "staff" {
		t.Fatalf("note audience: %v", err)
	}
	notes, err := b.Chat.ListNotes(ctx, "staff", id, "", 1)
	if err != nil || len(notes) != 1 || notes[0].Content != "备注二" {
		t.Fatalf("latest note: %v", err)
	}
	before, err := b.Chat.ListNotes(ctx, "staff", id, notes[0].NoteID, 1)
	if err != nil || len(before) != 1 || before[0].Content != "备注一" {
		t.Fatalf("previous note: %v", err)
	}
	customer := openChat(t, b, "buyer")
	rows, err := b.Chat.ListForStaff(ctx, "staff")
	if err != nil || len(rows) != 1 {
		t.Fatalf("staff list: %v", err)
	}
	row := rows[0]
	if customer.LastSeq != reply.Seq || row.LastSeq != reply.Seq || row.Preview != "答复" || row.UnreadCount != 1 || row.PeerReadSeq != reply.Seq || customer.PeerReadSeq != question.Seq-1 || row.SelfReadSeq != customer.PeerReadSeq {
		t.Fatalf("bad summary: %+v / %+v", row, customer)
	}
	all, err := b.Consult.ListConsultations(ctx)
	if err != nil || len(all) != 1 || all[0].SessionCount != 2 || all[0].LastCustomerMessage != "追问" || all[0].LastReplySenderType != SenderStaff || all[0].LastReplyMessage != "答复" {
		t.Fatalf("consultations=%+v err=%v", all, err)
	}
	ai, err := b.Consult.ListAISessions(ctx)
	if err != nil || len(ai) != 1 || ai[0].LastCustomerMessage != "首问" || ai[0].LastReplyMessage != "" {
		t.Fatalf("AI directory=%+v err=%v", ai, err)
	}
}
