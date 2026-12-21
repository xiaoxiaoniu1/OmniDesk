package eventbus

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

func TestCoalesceMediaAndText(t *testing.T) {
	photo := &aiv1.AttachmentMeta{AttachmentId: "p"}
	video := &aiv1.AttachmentMeta{AttachmentId: "v"}
	history := []*aiv1.HistoryMessage{
		{SenderType: imservice.SenderCustomer, Content: "old"},
		{SenderType: imservice.SenderAI},
		{SenderType: imservice.SenderCustomer, Attachments: []*aiv1.AttachmentMeta{photo}},
		{SenderType: imservice.SenderCustomer, MessageType: imservice.MsgTypeVideo, Attachments: []*aiv1.AttachmentMeta{video, photo}},
	}
	if q, media := coalesce(history); q != "" || len(media) != 2 || media[0] != photo || media[1] != video {
		t.Fatalf("media only: %q, %d attachments", q, len(media))
	}
	history = append(history, &aiv1.HistoryMessage{SenderType: imservice.SenderCustomer, Content: "  如何修复？ "})
	if q, media := coalesce(history); q != "[图片]；[视频]；如何修复？" || len(media) != 2 {
		t.Fatalf("mixed: %q, %d attachments", q, len(media))
	}
}

func TestDeltaSequenceAndFallback(t *testing.T) {
	var stream replyStream
	req := &aiv1.AgentReplyRequest{ConversationId: "c", GenerationId: "gen"}
	first := stream.delta(req, &aiv1.StreamDelta{ChunkSeq: 5, CumulativeReasoning: " thinking "})
	second := stream.delta(req, &aiv1.StreamDelta{CumulativeText: "answer [资料 1]"})
	if !strings.Contains(string(first), `"reasoning":"thinking"`) ||
		!strings.Contains(string(second), `"chunk_seq":6`) || strings.Contains(string(second), "资料") {
		t.Fatalf("invalid frames: %s %s", first, second)
	}
	timeout := stream
	timeout.finish(nil, context.DeadlineExceeded)
	if timeout.final != nil || timeout.fallback.GetErrorCode() != "MODEL_TIMEOUT" {
		t.Fatal("timeout published partial answer")
	}
	stream.finish(nil, nil)
	if strings.TrimSpace(stream.final.GetContent()) != "answer" {
		t.Fatal("clean stream did not preserve last cumulative delta")
	}
}

type streamStub struct {
	port.AiEnginePort
	run func(context.Context, *aiv1.AgentReplyRequest) error
}

func (s streamStub) StreamAgentReply(ctx context.Context, req *aiv1.AgentReplyRequest, _ func(*aiv1.AgentReplyEvent) error) error {
	return s.run(ctx, req)
}

func seedTurn(t *testing.T, env *testutil.Env) (*Bus, kafkaOutboxEnvelope) {
	t.Helper()
	cfg := &config.Config{IM: config.IMConfig{ReplyLeaseSeconds: 5, ReplyTimeoutSeconds: 15}}
	b := NewBus(cfg, env.DB, env.RDB, nil, nil, nil, nil, nil, nil)
	t.Cleanup(b.Stop)
	conv, customer, session, msg, gen := ids.NewID(), ids.NewID(), ids.NewID(), ids.NewID(), ids.NewID()
	for _, row := range []any{
		&model.IMConversation{ConversationID: conv, CustomerID: customer, NextSeq: 2},
		&model.IMSession{ConversationID: conv, CustomerID: customer, SessionID: session, SessionKind: imservice.KindAgent,
			CurrentGenerationID: &gen, Mode: imservice.ModeAIAgent, Status: imservice.StatusOpen, ExpiresAt: time.Now().Add(time.Hour)},
		&model.IMMessage{MessageID: msg, ConversationID: conv, SessionID: session, Seq: 1, SenderType: imservice.SenderCustomer,
			MessageType: imservice.MsgTypeText, ContentJSON: `{"text":"test"}`},
	} {
		if err := env.DB.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	payload := ws.BuildOutboxPayload(ws.AudienceCustomer, customer, "", nil, "", ws.BuildAIReplyRequested(conv, msg, gen))
	return b, kafkaOutboxEnvelope{AggregateID: conv, EventType: ws.EventAIReplyRequested, PayloadJSON: payload}
}

func TestLostLeaseCancelsSilentStream(t *testing.T) {
	env := testutil.NewEnv(t)
	b, event := seedTurn(t, env)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	b.SetAiEnginePort(streamStub{run: func(stream context.Context, req *aiv1.AgentReplyRequest) error {
		if err := env.RDB.Del(ctx, agentLockPrefix+req.ConversationId).Err(); err != nil {
			t.Fatal(err)
		}
		<-stream.Done() // 不再发分片，只有看门狗能提前中断。
		return stream.Err()
	}})
	if err := b.handleAIReplyRequested(ctx, event); !errors.Is(err, errConversationLocked) || ctx.Err() != nil {
		t.Fatalf("lost watchdog did not cancel stream: %v, parent=%v", err, ctx.Err())
	}
	var task model.AgentTask
	if err := env.DB.First(&task).Error; err != nil || task.Status != "ABANDONED" || task.FinishedAt == nil {
		t.Fatalf("unfinished task: %s err=%v", task.Status, err)
	}
}

func TestRelayDepthLimit(t *testing.T) {
	env := testutil.NewEnv(t)
	b, event := seedTurn(t, env)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	calls := 0
	b.SetAiEnginePort(streamStub{run: func(_ context.Context, req *aiv1.AgentReplyRequest) error {
		calls++
		if calls > 6 {
			t.Fatal("exceeded initial turn plus five relays")
		}
		if err := env.DB.Model(&model.IMSession{}).Where("session_id = ?", req.SessionId).
			Update("current_generation_id", ids.NewID()).Error; err != nil {
			t.Fatal(err)
		}
		return context.Canceled
	}})
	if err := b.handleAIReplyRequested(ctx, event); err != nil || calls != 6 {
		t.Fatalf("relay calls=%d err=%v", calls, err)
	}
	var abandoned int64
	if err := env.DB.Model(&model.AgentTask{}).Where("status = ?", "ABANDONED").Count(&abandoned).Error; err != nil || abandoned != 6 {
		t.Fatalf("abandoned=%d err=%v", abandoned, err)
	}
}

func TestReplyCommitRollbackAndRetry(t *testing.T) {
	env := testutil.NewEnv(t)
	b, event := seedTurn(t, env)
	ctx := context.Background()
	injected := errors.New("fail second outbox insert")
	fail := true
	err := env.DB.Callback().Create().Before("gorm:create").Register("test:fail_finish", func(tx *gorm.DB) {
		row, ok := tx.Statement.Dest.(*model.IMOutbox)
		if ok && row.EventType == ws.EventAIMessageFinish && fail {
			fail = false
			tx.AddError(injected)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.handleAIReplyRequested(ctx, event); !errors.Is(err, injected) {
		t.Fatalf("missing transaction error: %v", err)
	}
	check := func(seq, replies, outbox int64, notifications int) {
		t.Helper()
		var conv model.IMConversation
		if err := env.DB.First(&conv).Error; err != nil || conv.NextSeq != seq {
			t.Fatalf("next seq=%d, expected %d, err=%v", conv.NextSeq, seq, err)
		}
		var count int64
		if err := env.DB.Model(&model.IMMessage{}).Where("source_generation_id IS NOT NULL").Count(&count).Error; err != nil || count != replies {
			t.Fatalf("replies=%d, expected %d, err=%v", count, replies, err)
		}
		if err := env.DB.Model(&model.IMOutbox{}).Count(&count).Error; err != nil || count != outbox || len(b.notifyCh) != notifications {
			t.Fatalf("outbox=%d notifications=%d, err=%v", count, len(b.notifyCh), err)
		}
	}
	check(2, 0, 0, 0)
	for range 2 {
		if err := b.handleAIReplyRequested(ctx, event); err != nil {
			t.Fatal(err)
		}
		check(3, 1, 2, 1)
	}
}
