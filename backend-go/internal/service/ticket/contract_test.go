package ticket_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestReplayReconcileAndQueryOwnership(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := ticket.NewService(env.DB, config.TicketConfig{}, nil)
	ctx := t.Context()
	actor := ticket.ActorContext{CustomerID: "a", SourceMessageID: "m", GenerationID: "gen"}
	input := map[string]any{"ticket_title": "标题", "problem_description": "详情", "contact": "secret@example.org"}
	order, err := svc.CreateOrUpdate(ctx, actor, "bug.general", input)
	if err != nil || !order.OK {
		t.Fatalf("create: %v", err)
	}
	id := order.WorkOrder.WorkOrderID
	other := actor
	other.CustomerID = "b"
	if r, err := svc.CreateOrUpdate(ctx, other, "bug.general", input); err != nil || r.Status != "FORBIDDEN" || r.WorkOrder != nil {
		t.Fatal("cross-customer replay")
	}
	if r, err := svc.CreateOrUpdate(ctx, other, "bug.general", map[string]any{"work_order_id": id, "contact": "x"}); err != nil || r.Status != "FORBIDDEN" || r.WorkOrder != nil {
		t.Fatal("cross-customer patch")
	}
	if r, err := svc.Cancel(ctx, other, "", id, "", ""); err != nil || r.Status != "FORBIDDEN" || r.WorkOrder != nil {
		t.Fatal("cross-customer cancel")
	}
	if r, err := svc.FindForReconcileByKey(ctx, "gen:bug.general", "b", "m", "bug.general"); err != nil || r != nil {
		t.Fatal("cross-customer reconcile by key")
	}
	if r, err := svc.FindForReconcileByID(ctx, "b", id); err != nil || r != nil {
		t.Fatal("cross-customer reconcile by ID")
	}
	if r, err := svc.FindForReconcileByKey(ctx, "other", "a", "m", "BUG_GENERAL"); err != nil || r == nil || r.WorkOrderID != id {
		t.Fatal("message fallback failed")
	}
	if rows, err := svc.QueryCustomerOrders(ctx, "b", "", "", "", id, "", 5); err != nil || rows == nil || len(rows) != 0 {
		t.Fatal("expected empty list for different owner")
	}

	rolled, err := svc.CancelForAgentRollback(ctx, "a", id, "task", "")
	if err != nil || !rolled.OK {
		t.Fatalf("rollback: %v", err)
	}
	if again, err := svc.Cancel(ctx, actor, "bug.general", id, "", ""); err != nil || !again.OK {
		t.Fatal("repeat cancel failed")
	}
	detail, err := svc.GetAdminOrderDetail(ctx, id, "staff")
	if err != nil || len(detail.Events) != 2 || detail.CancelReason == nil || *detail.CancelReason != ticket.CancelReasonAgentRollback {
		t.Fatal("rollback event changed")
	}
	event := detail.Events[1]
	if event.ActorType != "SYSTEM" || event.ActorID != ticket.CancelActorAgentRollback || event.SourceMessageID != nil || !strings.Contains(event.Note, "taskId=task") {
		t.Fatal("wrong rollback audit actor")
	}
	rows, err := svc.QueryCustomerOrders(ctx, "a", "All", "BUG_GENERAL", "cancelled", id, order.WorkOrder.TicketNo, 0)
	if err != nil || len(rows) != 1 || rows[0].Status != "cancelled" {
		t.Fatalf("query returned %d rows: %v", len(rows), err)
	}
	body, err := json.Marshal(rows)
	if err != nil || strings.Contains(string(body), "secret") || strings.Contains(string(body), "详情") {
		t.Fatal("query exposed private payload")
	}

	actor.GenerationID = ""
	another, err := svc.CreateOrUpdate(ctx, actor, "bug.general", input)
	if err != nil || !another.OK || another.WorkOrder.WorkOrderID == id {
		t.Fatal("terminal order suppressed new generation")
	}
	replay, err := svc.CreateOrUpdate(ctx, actor, "bug.general", input)
	if err != nil || !replay.OK || replay.WorkOrder.WorkOrderID != another.WorkOrder.WorkOrderID {
		t.Fatal("missing generation replay failed")
	}
	page, err := svc.ListAdminOrders(ctx, "bug", "BUG_GENERAL", "cancelled", "标题", 0, 0)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].WorkOrderID != id || page.Page != 1 || page.PageSize != 15 || page.StatusCounts["SUBMITTED"] != 1 || page.StatusCounts["CANCELLED"] != 1 {
		t.Fatalf("unexpected filtered page: %+v %v", page, err)
	}
}

func TestAttachmentMergeAndOwnership(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := ticket.NewService(env.DB, config.TicketConfig{}, nil)
	ctx := t.Context()
	actor := ticket.ActorContext{CustomerID: "a", ConversationID: "conv"}
	seedReadyAttachment(t, env, "other", "a", "other", "image/png")
	seedReadyAttachment(t, env, "video", "a", "conv", "video/mp4")
	seedReadyAttachment(t, env, "draft", "a", "conv", "image/png")
	if err := env.DB.Model(&model.IMAttachment{}).Where("attachment_id = ?", "draft").Update("message_id", nil).Error; err != nil {
		t.Fatal(err)
	}
	var images []string
	for j := range 11 {
		id := fmt.Sprintf("img%d", j)
		images = append(images, id)
		seedReadyAttachment(t, env, id, "a", "conv", "image/png")
	}
	input := map[string]any{"ticket_title": "标题", "problem_description": "描述", "original_image_list": images[:9], "keywords": []string{"old"}}
	created, err := svc.CreateOrUpdate(ctx, actor, "bug.general", input)
	if err != nil || !created.OK {
		t.Fatalf("create: %v", err)
	}
	id := created.WorkOrder.WorkOrderID
	patch := map[string]any{"work_order_id": id}
	for _, invalid := range []string{"absent", "other", "video", "draft"} {
		patch["original_image_list"] = []string{invalid}
		res, err := svc.CreateOrUpdate(ctx, actor, "bug.general", patch)
		if err != nil || res.ErrorCode != "INVALID_FIELD" || res.Field != "original_image_list" {
			t.Errorf("unexpected outcome for %s: %+v %v", invalid, res, err)
		}
	}
	patch["original_image_list"] = []string{"img9", "img10"}
	if res, err := svc.CreateOrUpdate(ctx, actor, "bug.general", patch); err != nil || res.ErrorCode != "ATTACHMENT_LIMIT_EXCEEDED" {
		t.Fatal("accepted >10 merged attachments")
	}
	patch["original_image_list"] = []string{"img0", "img9"}
	patch["effect_image_list"] = []string{"img9"}
	patch["original_video_list"] = []string{"video"}
	patch["keywords"] = []string{"new"}
	actor.SourceMessageID = " msg "
	if r, err := svc.CreateOrUpdate(ctx, actor, "bug.general", patch); err != nil || !r.OK {
		t.Fatalf("patch: %v", err)
	}
	detail, err := svc.GetAdminOrderDetail(ctx, id, "staff")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range detail.Attachments {
		ids = append(ids, item.AttachmentID)
	}
	if !slices.Equal(ids, append(slices.Clone(images[:10]), "video")) {
		t.Fatalf("wrong attachment order: %v", ids)
	}
	if len(detail.Events) != 2 || detail.Events[1].SourceMessageID == nil || *detail.Events[1].SourceMessageID != "msg" || strings.Contains(detail.Events[1].DiffJSON, "ticket_title") {
		t.Fatal("patch audit must only contain changes")
	}
	if _, ok := detail.Payload["work_order_id"]; ok || fmt.Sprint(detail.Payload["keywords"]) != "[new]" {
		t.Fatal("control ID persisted or ordinary list appended")
	}
}
