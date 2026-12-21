package eventbus

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

func TestNotifyRespectsRetryDeadline(t *testing.T) {
	env := testutil.NewEnv(t)
	b := NewBus(nil, env.DB, nil, nil, nil, nil, nil, nil, nil)
	defer b.Stop()
	row := model.IMOutbox{
		EventID: "retry", Status: "PENDING", Attempts: 1, EventType: ws.EventMessageCreated,
		NextRetryAt: time.Now().Add(time.Minute),
	}
	if err := env.DB.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	b.claimAndDispatchByIDs(context.Background(), []string{row.EventID})
	var got model.IMOutbox
	if err := env.DB.First(&got, row.ID).Error; err != nil || got.Status != "PENDING" || got.Attempts != 1 {
		t.Fatalf("early retry: status=%s attempts=%d err=%v", got.Status, got.Attempts, err)
	}
}

func TestConcurrentStartStopDrain(t *testing.T) {
	b := NewBus(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				b.Start(ctx)
				b.Notify("event")
				b.DrainOnce(ctx)
				b.Stop()
			}
		}()
	}
	wg.Wait()
	b.Stop()
}

func TestDeliveryAttemptFencing(t *testing.T) {
	env := testutil.NewEnv(t)
	b := NewBus(nil, env.DB, nil, nil, nil, nil, nil, nil, nil)
	defer b.Stop()
	row := model.IMOutbox{
		EventID: "attempt", Status: "PROCESSING", Attempts: 2, NextRetryAt: time.Now(),
	}
	if err := env.DB.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, ok := b.currentEnvelope(ctx, []byte(`{"event_id":"attempt","attempts":1}`)); ok {
		t.Fatal("stale Kafka delivery accepted")
	}
	b.finishDelivery(kafkaOutboxEnvelope{EventID: row.EventID, Attempts: 1}, nil)
	active, ok := b.currentEnvelope(ctx, []byte(`{"event_id":"attempt","attempts":2}`))
	if !ok {
		t.Fatal("stale completion invalidated a newer lease")
	}
	b.finishDelivery(active, context.DeadlineExceeded)
	var got model.IMOutbox
	if err := env.DB.First(&got, row.ID).Error; err != nil || got.Status != "PENDING" || got.LeaseUntil != nil || !got.NextRetryAt.After(row.NextRetryAt) {
		t.Fatalf("failed attempt did not back off: %v, status=%s", err, got.Status)
	}
}

type waitingRealtime struct {
	port.RealtimePort
	started chan struct{}
}

func (r waitingRealtime) DeliverToAudience(ctx context.Context, _ port.AudienceDelivery) error {
	close(r.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestStopCancelsManualDrain(t *testing.T) {
	env := testutil.NewEnv(t)
	started := make(chan struct{})
	rt := waitingRealtime{started: started}
	b := NewBus(nil, env.DB, nil, nil, rt, nil, nil, nil, nil)
	payload := ws.BuildOutboxPayload(ws.AudienceCustomer, "c", "", nil, "", ws.BuildMessageCreated(ws.MessageWire{}))
	if err := env.DB.Create(&model.IMOutbox{
		EventID: "manual", EventType: ws.EventMessageCreated, PayloadJSON: payload, Status: "PENDING", NextRetryAt: time.Now(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go b.DrainOnce(ctx)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("manual drain did not deliver")
	}
	stopped := make(chan struct{})
	go func() { b.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		cancel()
		<-stopped
		t.Fatal("Stop did not cancel manual delivery")
	}
}

func TestSaturatedAIWorkersDoNotBlockRealtime(t *testing.T) {
	env := testutil.NewEnv(t)
	cfg := &config.Config{IM: config.IMConfig{OutboxBatchSize: 1}}
	b := NewBus(cfg, env.DB, nil, nil, nil, nil, nil, nil, nil)
	defer b.Stop()
	for range cap(b.aiSem) {
		b.aiSem <- struct{}{}
	}
	now := time.Now()
	rows := []model.IMOutbox{
		{EventID: "queued", EventType: ws.EventAIReplyRequested, Status: "PENDING", NextRetryAt: now},
		{EventID: "live", EventType: ws.EventMessageCreated, Status: "PENDING", NextRetryAt: now,
			PayloadJSON: ws.BuildOutboxPayload(ws.AudienceCustomer, "c", "", nil, "", ws.BuildMessageCreated(ws.MessageWire{}))},
	}
	if err := env.DB.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	b.DrainOnce(context.Background())
	var got []model.IMOutbox
	if err := env.DB.Order("id").Find(&got).Error; err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Attempts != 0 || got[0].LeaseUntil != nil || got[1].Status != "DONE" {
		t.Fatal("AI backlog consumed the realtime scan slot or acquired a lease without a worker")
	}
}
