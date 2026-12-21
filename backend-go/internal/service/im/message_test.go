package im

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

func TestMediaAuthorizationOrderingAndExclusiveBinding(t *testing.T) {
	env, _ := newTestIM(t, nil)
	cfg := &config.Config{Kodo: config.KodoConfig{Enabled: true, AccessKey: "test", SecretKey: "test", Domain: "https://cdn.example.org"}}
	b := NewBundle(cfg, env.DB, env.RDB, nil, nil, nil, nil, nil, nil, nil)
	ctx := t.Context()
	c := openChat(t, b, "buyer")
	upload := func(mime string) string {
		t.Helper()
		grant, err := b.Attachment.Initiate(ctx, "buyer", c.ConversationID, "test", mime, 1234)
		if err != nil || strings.Count(grant.Token, ":") != 2 || !strings.HasPrefix(grant.Key, "chat/"+c.ConversationID+"/") {
			t.Fatalf("upload grant: %v", err)
		}
		if _, err := b.Attachment.Complete(ctx, "other", grant.ID); err == nil {
			t.Fatal("cross-customer completion")
		}
		if _, err := b.Attachment.Complete(ctx, "buyer", grant.ID); err != nil {
			t.Fatal(err)
		}
		return grant.ID
	}
	a, bID, video := upload("image/png"), upload("image/jpeg"), upload("video/mp4")
	id := c.ConversationID
	if _, err := b.Handoff.CustomerTransfer(ctx, "buyer", id); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Attachment.ReadURL(ctx, SenderStaff, "staff", a); err == nil {
		t.Fatal("staff read unsent media")
	}
	for _, bad := range [][]string{{video, a}, {a, a}, {a, "unknown"}} {
		if _, err := b.Chat.SendMessage(ctx, SenderCustomer, "buyer", id, "rejected", "", bad); err == nil {
			t.Fatal("invalid batch accepted")
		}
	}
	msg, err := b.Chat.SendMessage(ctx, SenderCustomer, "buyer", id, "pictures", "", []string{bID, a})
	if err != nil || msg.URL != nil || len(msg.Attachments) != 2 || msg.Attachments[0].ID != bID || msg.Attachments[1].ID != a {
		t.Fatalf("batch order: %v", err)
	}
	if u, err := b.Attachment.ReadURL(ctx, SenderStaff, "staff", a); err != nil || !strings.Contains(u, "&token=") {
		t.Fatalf("missing signed URL: %v", err)
	}
	var accepted atomic.Int32
	runTogether(6, func(i int) {
		m, err := b.Chat.SendMessage(ctx, SenderCustomer, "buyer", id, fmt.Sprintf("video_%02d", i), "", []string{video})
		if err == nil {
			accepted.Add(1)
			if m.MessageType != MsgTypeVideo || m.URL == nil || !strings.Contains(*m.URL, "&token=") {
				t.Error("missing video signature")
			}
		}
	})
	if accepted.Load() != 1 {
		t.Fatalf("video bound %d times", accepted.Load())
	}
	orphan := upload("image/gif")
	if err := env.DB.Model(&model.IMAttachment{}).Where("conversation_id = ?", id).Update("created_at", time.Now().Add(-25*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if removed, err := b.Attachment.CleanupExpired(ctx); err != nil || removed != 1 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	if _, err := b.Attachment.ReadURL(ctx, SenderCustomer, "buyer", orphan); err == nil {
		t.Fatal("expired orphan still available")
	}
	if _, err := b.Attachment.ReadURLForStaffWorkOrder(ctx, "staff", video); err != nil {
		t.Fatal(err)
	}
}

type traceCounter struct {
	port.EvalTraceRecorder
	count atomic.Int32
}

func (r *traceCounter) RecordTrace(context.Context, port.EvalTraceInput) error {
	r.count.Add(1)
	return nil
}

func TestConcurrentFAQReplayAndOutbox(t *testing.T) {
	env, b := newTestIM(t, nil)
	ctx := t.Context()
	if err := env.DB.Create(&model.FAQItem{FAQID: "faq", Question: "如何导出", AnswerShort: "点击导出", Status: "ENABLED", SourceURL: "https://example.org"}).Error; err != nil {
		t.Fatal(err)
	}
	c := openChat(t, b, "buyer")
	rec := &traceCounter{}
	b.Chat.SetEvalTraceRecorder(rec)
	runTogether(8, func(_ int) {
		m, err := b.Chat.SelectFAQ(ctx, SenderCustomer, "buyer", c.ConversationID, "client_1", "faq")
		if err != nil || m.Seq != c.LastSeq+1 {
			t.Errorf("FAQ selection: %v", err)
		}
	})
	if rec.count.Load() != 1 {
		t.Fatal("replay recorded extra traces")
	}
	var rows []model.IMMessage
	if err := env.DB.Where("seq > ?", c.LastSeq).Order("seq").Find(&rows).Error; err != nil || len(rows) != 2 {
		t.Fatalf("FAQ pair: %v", err)
	}
	q, a := rows[0], rows[1]
	if q.ClientMsgID == nil || q.SourceGenerationID != nil || a.ClientMsgID != nil || a.SourceGenerationID == nil || *a.SourceGenerationID == "" || q.Seq+1 != a.Seq {
		t.Fatal("FAQ sequence or nullable keys changed")
	}
	var events []model.IMOutbox
	if err := env.DB.Order("id DESC").Limit(3).Find(&events).Error; err != nil || len(events) != 3 {
		t.Fatalf("events: %v", err)
	}
	for i, kind := range []string{ws.EventAIMessageFinish, ws.EventMessageCreated, ws.EventMessageCreated} {
		payload, id, frame, err := ws.ParseOutboxPayload(events[i].EventID, events[i].PayloadJSON)
		var event ws.EventEnvelope
		if err != nil || json.Unmarshal(frame, &event) != nil || event.Type != kind || id != c.ConversationID || payload.Audience != ws.AudienceCustomer {
			t.Fatalf("event %d: %v", i, err)
		}
		if i == 0 && (event.Payload["generation_id"] != *a.SourceGenerationID || event.Payload["message_id"] != a.MessageID || payload.Seq != nil) {
			t.Fatal("wrong FAQ finish")
		}
		if i > 0 && (payload.Seq == nil || *payload.Seq != a.Seq+1-int64(i)) {
			t.Fatal("incorrect message sequence")
		}
	}
	b.Chat.SetEvalTraceRecorder(nil)
	for _, helpful := range []bool{true, false} {
		if err := b.Chat.FeedbackFAQ(ctx, "buyer", a.MessageID, helpful); err != nil {
			t.Fatal(err)
		}
	}
	var votes []model.FAQFeedback
	if err := env.DB.Find(&votes).Error; err != nil || len(votes) != 1 || votes[0].Helpful != 0 {
		t.Fatalf("FAQ vote overwrite: %v", err)
	}
}

func TestFeedbackKeepsFirstVoteAndOpaquePayload(t *testing.T) {
	env, b := newTestIM(t, nil)
	c := openChat(t, b, "buyer")
	ctx := t.Context()
	row := model.IMMessage{MessageID: "reply", ConversationID: c.ConversationID, SenderType: SenderAI, MessageType: MsgTypeText, ContentJSON: `{"text":"答复","meta":{"id":9007199254740993}}`}
	if err := env.DB.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"UP", "DOWN"} {
		if saved, err := b.Chat.FeedbackMessage(ctx, "buyer", c.ConversationID, row.MessageID, v); err != nil || saved != "UP" {
			t.Fatalf("vote=%s err=%v", saved, err)
		}
	}
	if err := env.DB.First(&row, row.ID).Error; err != nil || !strings.Contains(row.ContentJSON, "9007199254740993") {
		t.Fatalf("integer precision changed: %v", err)
	}
}
