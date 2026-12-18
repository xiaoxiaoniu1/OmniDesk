package im_test

import (
	"context"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

type stubOnlineRealtime struct {
	online map[string]bool
}

func (s *stubOnlineRealtime) DeliverToAudience(_ context.Context, _ port.AudienceDelivery) error {
	return nil
}
func (s *stubOnlineRealtime) PushToCustomer(_ context.Context, _ string, _ []byte) error {
	return nil
}
func (s *stubOnlineRealtime) IsStaffOnline(_ context.Context, staffID string) bool {
	return s.online[staffID]
}
func (s *stubOnlineRealtime) OnlineStaffIDs(_ context.Context) []string {
	var res []string
	for id, ok := range s.online {
		if ok {
			res = append(res, id)
		}
	}
	return res
}

func TestIMServicesLifecycleAttachmentsAssignAndMaintenance(t *testing.T) {
	env := testutil.NewEnv(t)
	sqlDB, _ := env.DB.DB()
	sqlDB.SetMaxOpenConns(1)

	ctx := context.Background()
	cfg := &config.Config{
		Kodo: config.KodoConfig{
			Enabled: false,
			Bucket:  "omnidesk-test",
			Domain:  "https://cdn.example.com",
		},
		IM: config.IMConfig{
			OutboxRetentionHours: 1,
			Assign: config.IMAssignConfig{
				Enabled:        true,
				LeaseSeconds:   10,
				SweepBatch:     20,
				MaxWaitMinutes: 5,
			},
		},
	}

	// 预置一条 FAQ 与两名坐席
	faqID := ids.NewID()
	if err := env.DB.Create(&model.FAQItem{
		FAQID:       faqID,
		Product:     "云文档",
		Question:    "如何导出云文档为 PDF？",
		AnswerShort: "点击文档右上角「...」菜单选择导出为 PDF。",
		Status:      "ENABLED",
		Priority:    10,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}).Error; err != nil {
		t.Fatalf("seed faq: %v", err)
	}

	staffLow := ids.NewID()
	staffHigh := ids.NewID()
	now := time.Now()
	for _, u := range []model.AdminUser{
		{UserID: staffLow, Email: "low@example.com", Nickname: "初级客服", Status: 1, CreateTime: now, UpdateTime: now},
		{UserID: staffHigh, Email: "high@example.com", Nickname: "高级专家", Status: 1, CreateTime: now, UpdateTime: now},
	} {
		if err := env.DB.Create(&u).Error; err != nil {
			t.Fatalf("seed admin: %v", err)
		}
	}

	rt := &stubOnlineRealtime{online: map[string]bool{
		staffLow:  true,
		staffHigh: true,
	}}
	signer := kodo.NewSigner(cfg.Kodo)
	bundle := imservice.NewBundle(cfg, env.DB, env.RDB, signer, nil, nil, nil, nil, rt, nil)

	// 1. 打开客户大会话 -> 自动写入欢迎语 (seq=1) 与 FAQ 推荐卡片 (seq=2)
	custID := ids.NewID()
	conv, err := bundle.Chat.OpenForCustomer(ctx, custID)
	if err != nil {
		t.Fatalf("OpenForCustomer: %v", err)
	}
	if conv.Mode != imservice.ModeAIAgent || conv.LastSeq != 2 {
		t.Fatalf("expected AI_AGENT with last_seq=2 (welcome + faq card), got mode=%s last_seq=%d", conv.Mode, conv.LastSeq)
	}

	// 2. 幂等消息发送测试
	clientMsgID := ids.NewID()
	m1, err := bundle.Chat.SendMessage(ctx, port.ActorCustomer, custID, conv.ConversationID, clientMsgID, "你好", nil)
	if err != nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	m2, err := bundle.Chat.SendMessage(ctx, port.ActorCustomer, custID, conv.ConversationID, clientMsgID, "你好", nil)
	if err != nil {
		t.Fatalf("SendMessage duplicate: %v", err)
	}
	if m1.MessageID != m2.MessageID || m1.Seq != m2.Seq {
		t.Fatalf("client_msg_id idempotency broken: m1=%+v m2=%+v", m1, m2)
	}

	// 3. 附件直传凭证 -> Complete -> 绑定发送图片消息 -> 签名下载链接
	grant, err := bundle.Attachment.Initiate(ctx, custID, conv.ConversationID, "screen.png", "image/png", 4096)
	if err != nil {
		t.Fatalf("Attachment.Initiate: %v", err)
	}
	completed, err := bundle.Attachment.Complete(ctx, custID, grant.ID)
	if err != nil || completed.ID != grant.ID {
		t.Fatalf("Attachment.Complete: %v", err)
	}
	imgMsg, err := bundle.Chat.SendMessage(ctx, port.ActorCustomer, custID, conv.ConversationID, ids.NewID(), "", []string{grant.ID})
	if err != nil {
		t.Fatalf("SendMessage with image attachment: %v", err)
	}
	if imgMsg.MessageType != imservice.MsgTypeImage || len(imgMsg.Attachments) != 1 {
		t.Fatalf("expected IMAGE message with 1 attachment, got %+v", imgMsg)
	}
	dlURL, err := bundle.Attachment.ReadURL(ctx, port.ActorCustomer, custID, grant.ID)
	if err != nil || dlURL == "" {
		t.Fatalf("Attachment.ReadURL: url=%q err=%v", dlURL, err)
	}

	// 4. 点击 FAQ 词条 + FAQ 反馈
	faqUserMsg, err := bundle.Chat.SelectFAQ(ctx, port.ActorCustomer, custID, conv.ConversationID, ids.NewID(), faqID)
	if err != nil {
		t.Fatalf("SelectFAQ: %v", err)
	}
	msgs, err := bundle.Chat.ListMessages(ctx, port.ActorCustomer, custID, conv.ConversationID, nil, 50)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	lastMsg := msgs[len(msgs)-1]
	if lastMsg.SenderType != imservice.SenderAI || lastMsg.FAQID == nil || *lastMsg.FAQID != faqID || lastMsg.Seq != faqUserMsg.Seq+1 {
		t.Fatalf("unexpected FAQ AI answer message: %+v", lastMsg)
	}
	if err := bundle.Chat.FeedbackFAQ(ctx, custID, lastMsg.MessageID, true); err != nil {
		t.Fatalf("FeedbackFAQ: %v", err)
	}

	// 5. 配置坐席技能优先级 -> 转人工 -> 自动按高优先级技能组分配给 staffHigh
	pLow, cLow, en := 10, 5, true
	if _, err := bundle.Staff.SaveConfig(ctx, staffLow, imservice.StaffConfigSaveInput{
		Nickname: "初级客服", Priority: &pLow, Capacity: &cLow, SkillGroup: "general", Enabled: &en,
	}); err != nil {
		t.Fatalf("SaveConfig low: %v", err)
	}
	pHigh, cHigh := 100, 5
	if _, err := bundle.Staff.SaveConfig(ctx, staffHigh, imservice.StaffConfigSaveInput{
		Nickname: "高级专家", Priority: &pHigh, Capacity: &cHigh, SkillGroup: "vip", Enabled: &en,
	}); err != nil {
		t.Fatalf("SaveConfig high: %v", err)
	}

	mode, err := bundle.Handoff.TransferToHuman(ctx, conv.ConversationID, custID, "need human")
	if err != nil || mode != imservice.ModeQueueing {
		t.Fatalf("TransferToHuman: mode=%s err=%v", mode, err)
	}

	assigned, err := bundle.Assign.DistributeOnce(ctx)
	if err != nil || !assigned {
		t.Fatalf("expected DistributeOnce to assign queued session, assigned=%v err=%v", assigned, err)
	}

	staffConvs, err := bundle.Chat.ListForStaff(ctx, staffHigh)
	if err != nil || len(staffConvs) != 1 {
		t.Fatalf("ListForStaff: len=%d err=%v", len(staffConvs), err)
	}
	if staffConvs[0].Mode != imservice.ModeHumanAgent || staffConvs[0].AssignedStaffID == nil || *staffConvs[0].AssignedStaffID != staffHigh {
		t.Fatalf("expected conversation assigned to staffHigh in HUMAN_AGENT mode, got %+v", staffConvs[0])
	}

	// 6. 坐席转交给 staffLow -> 坐席结束会话 -> 验证维护脚本执行成功
	transferred, err := bundle.Handoff.StaffTransfer(ctx, staffHigh, conv.ConversationID, staffLow)
	if err != nil || transferred.AssignedStaffID == nil || *transferred.AssignedStaffID != staffLow {
		t.Fatalf("StaffTransfer to staffLow failed: %+v err=%v", transferred, err)
	}
	closedConv, err := bundle.Handoff.StaffClose(ctx, staffLow, conv.ConversationID)
	if err != nil || closedConv.Mode != imservice.ModeClosed {
		t.Fatalf("StaffClose failed: %+v err=%v", closedConv, err)
	}

	for _, h := range bundle.Maintenance {
		if _, err := h.Execute(ctx); err != nil {
			t.Fatalf("maintenance handler %s failed: %v", h.ScriptCode(), err)
		}
	}
}
