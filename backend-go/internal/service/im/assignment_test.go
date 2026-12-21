package im

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

type onlineStaff struct{ port.RealtimePort }

func (onlineStaff) IsStaffOnline(context.Context, string) bool { return true }

func seedStaff(t *testing.T, db *gorm.DB, id string, capacity int) {
	t.Helper()
	if err := db.Create(&model.AdminUser{UserID: id, Email: id + "@example.org", Nickname: id, Status: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.IMStaffProfile{StaffID: id, Status: StaffStatusAvailable, Capacity: capacity, Priority: 1}).Error; err != nil {
		t.Fatal(err)
	}
}

func queueCustomer(t *testing.T, b *Bundle, id string) *ConversationDTO {
	t.Helper()
	c := openChat(t, b, id)
	dto, err := b.Handoff.CustomerTransfer(t.Context(), id, c.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	return dto
}

func readTask(t *testing.T, db *gorm.DB, sessionID string) model.IMAssignTask {
	t.Helper()
	var task model.IMAssignTask
	if err := db.Where("session_id = ?", sessionID).Take(&task).Error; err != nil {
		t.Fatal(err)
	}
	return task
}

func TestConcurrentClaimsRespectCapacity(t *testing.T) {
	db := concurrentDB(t)
	b := NewBundle(nil, db, nil, nil, nil, nil, nil, nil, onlineStaff{}, nil)
	ctx := t.Context()
	seedStaff(t, db, "staff", 2)
	const n = 6
	var queued [n]*ConversationDTO
	for i := range n {
		queued[i] = queueCustomer(t, b, fmt.Sprintf("customer_%d", i))
	}
	var claimed atomic.Int32
	runTogether(2*n, func(i int) {
		if i < n {
			_, err := b.Handoff.StaffClaim(ctx, "staff", queued[i].ConversationID)
			var biz *errcode.BizError
			if err == nil {
				claimed.Add(1)
			} else if !errors.As(err, &biz) || biz.Code != errcode.CodeIllegalParameter {
				t.Errorf("claim: %v", err)
			}
		} else {
			ok, err := b.Assign.DistributeOnce(ctx)
			if err != nil {
				t.Errorf("dispatch: %v", err)
			}
			if ok {
				claimed.Add(1)
			}
		}
	})
	staff, err := b.Staff.Overview(ctx)
	if claimed.Load() != 2 || err != nil || len(staff) != 1 || staff[0].ActiveCount != 2 || staff[0].Assignable {
		t.Fatalf("accepted=%d staff=%+v err=%v", claimed.Load(), staff, err)
	}
	var nAssigned int
	for _, q := range queued {
		task := readTask(t, db, q.SessionID)
		if task.LeaseOwner != nil || task.LeaseUntil != nil {
			t.Fatal("leaked lease")
		}
		if task.Status == taskAssigned {
			nAssigned++
			if task.StaffID == nil || *task.StaffID != "staff" {
				t.Fatal("wrong assignment")
			}
		}
	}
	if nAssigned != 2 {
		t.Fatalf("assigned tasks=%d", nAssigned)
	}
}

func TestQueueOrderLoadAndLeaseFencing(t *testing.T) {
	env, b := newTestIM(t, onlineStaff{})
	ctx := t.Context()
	seedStaff(t, env.DB, "first", 2)
	seedStaff(t, env.DB, "second", 4)
	for _, staff := range []string{"first", "second"} {
		q := queueCustomer(t, b, staff+"-existing")
		if _, err := b.Handoff.StaffClaim(ctx, staff, q.ConversationID); err != nil {
			t.Fatal(err)
		}
	}
	q := queueCustomer(t, b, "next")
	later := queueCustomer(t, b, "later")
	task := readTask(t, env.DB, q.SessionID)
	if err := env.DB.Model(&task).Updates(map[string]any{"lease_owner": "new", "lease_until": time.Now().Add(time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := b.Assign.claimLeased(ctx, task, "old", StaffLoadCandidate{StaffID: "first"}); err != nil || ok {
		t.Fatalf("stale claim %v %v", ok, err)
	}
	if err := releaseLease(env.DB, task.TaskID, "old"); err != nil {
		t.Fatal(err)
	}
	current := readTask(t, env.DB, q.SessionID)
	if current.LeaseOwner == nil || *current.LeaseOwner != "new" || current.Attempts != 0 {
		t.Fatal("old worker released new lease")
	}
	if err := releaseLease(env.DB, task.TaskID, "new"); err != nil {
		t.Fatal(err)
	}
	if assigned, err := b.Assign.DistributeOnce(ctx); err != nil || !assigned {
		t.Fatalf("assignment failed: %v", err)
	}
	task = readTask(t, env.DB, q.SessionID)
	if task.StaffID == nil || *task.StaffID != "second" || readTask(t, env.DB, later.SessionID).Status != taskPending {
		t.Fatal("expected FIFO and 1/4 before 1/2")
	}
	if _, err := b.Handoff.StaffTransfer(ctx, "second", q.ConversationID, ""); err != nil {
		t.Fatal(err)
	}
	requeued := readTask(t, env.DB, q.SessionID)
	if requeued.Status != taskPending || requeued.StaffID != nil || requeued.Attempts != 0 || requeued.TaskID != task.TaskID {
		t.Fatal("requeue failed to reset existing task")
	}
	if ok, err := b.Assign.DistributeOnce(ctx); err != nil || !ok || readTask(t, env.DB, later.SessionID).Status != taskAssigned {
		t.Fatalf("requeue skipped line: %v", err)
	}
}

func TestQueueWriteFailureRollsBackHandoff(t *testing.T) {
	env, b := newTestIM(t, nil)
	ctx := t.Context()
	c := openChat(t, b, "buyer")
	m, err := b.Chat.SendMessage(ctx, SenderCustomer, "buyer", c.ConversationID, "req_0001", "转人工", nil)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("queue unavailable")
	if err := env.DB.Callback().Create().Before("gorm:create").Register("test:fail_queue", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*model.IMAssignTask); ok {
			db.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Handoff.CustomerTransfer(ctx, "buyer", c.ConversationID); !errors.Is(err, failure) {
		t.Fatalf("transfer: %v", err)
	}
	current := openChat(t, b, "buyer")
	var sess model.IMSession
	if err := env.DB.Where("session_id = ?", c.SessionID).Take(&sess).Error; err != nil {
		t.Fatal(err)
	}
	if current.Mode != ModeAIAgent || current.LastSeq != m.Seq || sess.CurrentGenerationID == nil || *sess.CurrentGenerationID != *m.TurnGenerationID {
		t.Fatal("handoff partially committed")
	}
}

func TestOverdueQueueOnceAndHiddenHistory(t *testing.T) {
	env, b := newTestIM(t, nil)
	ctx := t.Context()
	q := queueCustomer(t, b, "buyer")
	if _, err := b.Handoff.StaffClaim(ctx, "staff", q.ConversationID); err != nil {
		t.Fatal(err)
	}
	back, err := b.Handoff.StaffTransfer(ctx, "staff", q.ConversationID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.DB.Model(&model.IMAssignTask{}).Where("session_id = ?", q.SessionID).Update("queued_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	runTogether(8, func(_ int) {
		if err := b.Assign.prepareRound(ctx); err != nil {
			t.Error(err)
		}
	})
	task := readTask(t, env.DB, q.SessionID)
	customer, err := b.Chat.Sync(ctx, SenderCustomer, "buyer", q.ConversationID, back.LastSeq-1, 10)
	if err != nil || task.Notified != 1 || len(customer.Messages) != 2 || customer.Messages[0].Content != NoticeRequeue || customer.Messages[1].Content != NoticeBusy {
		t.Fatalf("customer history: %v %v", customer, err)
	}
	staff, err := b.Chat.Sync(ctx, SenderStaff, "staff", q.ConversationID, back.LastSeq-1, 10)
	if err != nil || staff.Watermark != customer.Watermark || len(staff.Messages) != 0 {
		t.Fatalf("staff history: %v %v", staff, err)
	}
	rows, err := b.Chat.ListMessages(ctx, SenderStaff, "staff", q.ConversationID, nil, 1)
	if err != nil || len(rows) != 1 || rows[0].Seq != back.LastSeq-1 {
		t.Fatalf("hidden page: %v", err)
	}
	var events []model.IMOutbox
	if err := env.DB.Order("id DESC").Limit(3).Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatal("missing queue events")
	}
	for i, aud := range []string{ws.AudienceCustomer, ws.AudienceCustomerAllStaff, ws.AudienceCustomer} {
		payload, convID, _, err := ws.ParseOutboxPayload(events[i].EventID, events[i].PayloadJSON)
		if err != nil || convID != q.ConversationID || payload.Audience != aud {
			t.Fatalf("queue event %d audience: %v", i, err)
		}
	}
}

func TestConcurrentWorkerStartStop(t *testing.T) {
	w := NewAssignWorker(nil, nil, nil, nil)
	ctx := t.Context()
	runTogether(8, func(_ int) {
		for range 10 {
			w.Start(ctx)
			w.Stop()
		}
	})
	w.Stop()
}

func TestExpiredQueueCannotClaimNewSession(t *testing.T) {
	env, b := newTestIM(t, onlineStaff{})
	ctx := t.Context()
	seedStaff(t, env.DB, "staff", 1)
	old := queueCustomer(t, b, "buyer")
	task := readTask(t, env.DB, old.SessionID)
	if err := env.DB.Model(&task).Updates(map[string]any{"lease_owner": "old", "lease_until": time.Now().Add(time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.DB.Model(&model.IMSession{}).Where("session_id = ?", old.SessionID).Update("expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := b.Maintenance[0].Execute(ctx); err != nil {
		t.Fatal(err)
	}
	expired := readTask(t, env.DB, old.SessionID)
	if expired.Status != taskCancelled || expired.LeaseOwner != nil || expired.LeaseUntil != nil {
		t.Fatal("expired queue still pending")
	}
	next := queueCustomer(t, b, "buyer")
	if ok, err := b.Assign.claimLeased(ctx, task, "old", StaffLoadCandidate{StaffID: "staff"}); ok || err != nil {
		t.Fatalf("old claim: %v %v", ok, err)
	}
	if next.SessionID == old.SessionID || next.LastSeq != old.LastSeq+1 || readTask(t, env.DB, next.SessionID).Status != taskPending {
		t.Fatal("stale worker affected new session")
	}
	if _, err := b.Staff.UpdateStatus(ctx, "staff", StaffStatusAway); err != nil {
		t.Fatal(err)
	}
	current := readTask(t, env.DB, next.SessionID)
	ok, err := b.Assign.tryAssignOne(ctx, current, []StaffLoadCandidate{{StaffID: "staff", Capacity: 1}})
	if err != nil || ok || readTask(t, env.DB, next.SessionID).Status != taskPending {
		t.Fatalf("assigned stale candidate: %v %v", ok, err)
	}
}
