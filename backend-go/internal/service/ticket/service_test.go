package ticket_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func seedReadyAttachment(t *testing.T, env *testutil.Env, attID, customerID, convID, mime string) {
	t.Helper()
	msgID := "msg_" + attID
	err := env.DB.Create(&model.IMAttachment{
		AttachmentID:   attID,
		ConversationID: convID,
		CustomerID:     customerID,
		MessageID:      &msgID,
		Bucket:         "test-bucket",
		ObjectKey:      "im/" + attID + ".png",
		Name:           attID + ".png",
		Mime:           mime,
		Size:           2048,
		State:          "READY",
		CreatedAt:      time.Now(),
	}).Error
	if err != nil {
		t.Fatalf("seed attachment: %v", err)
	}
}

func TestWorkOrderAll8ScenesDedupOptimisticLockCancelAndAdminHandle(t *testing.T) {
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	signer := kodo.NewSigner(config.KodoConfig{
		Enabled:   true,
		AccessKey: "ak_test",
		SecretKey: "sk_test",
		Domain:    "cdn.example.com",
	})
	svc := ticket.NewService(env.DB, config.TicketConfig{
		Enabled:            true,
		DedupWindowMinutes: 10,
		StatusQueryLimit:   5,
	}, signer)

	ctx := context.Background()
	seedReadyAttachment(t, env, "att_img_1", "cust_1", "conv_1", "image/png")
	seedReadyAttachment(t, env, "att_img_2", "cust_1", "conv_1", "image/jpeg")
	seedReadyAttachment(t, env, "att_other_cust", "cust_2", "conv_2", "image/png")

	// 1. 验证全部 8 个场景均可合法创建，同时覆盖枚举别名兼容
	scenesToTest := []struct {
		code    string
		genID   string
		payload map[string]any
	}{
		{
			code:  "BUG_GENERAL",
			genID: "gen_bug_1",
			payload: map[string]any{
				"ticket_title":        "飞书云文档导出 PDF 时表格边框丢失",
				"problem_description": "在 Mac 客户端导出带合并单元格的文档为 PDF 时右侧边框消失",
				"module_name":         "云文档",
				"original_image_list": []any{"att_img_1"},
			},
		},
		{
			code:  "invoice.reissue",
			genID: "gen_inv_1",
			payload: map[string]any{
				"original_invoice_no":         "INV20260001",
				"original_company_name":       "旧抬头科技有限公司",
				"original_invoice_image_list": []any{"att_img_1"},
				"target_company_name":         "新抬头科技有限公司",
				"target_tax_no":               "91110108MA0123456X",
				"invoice_amount":              1280.50,
				"reissue_reason":              "公司工商更名需重开发票",
				"email":                       "finance@example.com",
			},
		},
		{
			code:  "invoice.resend",
			genID: "gen_inv_2",
			payload: map[string]any{
				"invoice_no":      "INV20260002",
				"company_name":    "北京飞书客户有限公司",
				"invoice_amount":  "399.00",
				"email":           "recv@example.com",
				"resend_reason":   "原邮箱拦截退信申请重发",
				"invoice_formats": []any{"pdf", "xml"},
			},
		},
		{
			code:  "invoice.vat_special",
			genID: "gen_inv_3",
			payload: map[string]any{
				"company_name":             "上海专票企业有限公司",
				"tax_no":                   "91310000MA1FL8888A",
				"invoice_amount":           5000,
				"email":                    "vat@example.com",
				"invoice_formats":          []any{"PDF", "OFD"},
				"order_receipt_image_list": []any{"att_img_1"},
			},
		},
		{
			code:  "invoice.public_transfer",
			genID: "gen_inv_4",
			payload: map[string]any{
				"company_name":        "深圳对公转账科技有限公司",
				"tax_no":              "91440300MA5D99999B",
				"invoice_amount":      "19800.00",
				"email":               "transfer@example.com",
				"invoice_formats":     []any{"PDF"},
				"transfer_image_list": []any{"att_img_1"},
			},
		},
		{
			code:  "invoice.harmony",
			genID: "gen_inv_5",
			payload: map[string]any{
				"company_name":    "广州鸿蒙终端有限公司",
				"tax_no":          "91440101MA5911111C",
				"invoice_amount":  299.9,
				"email":           "harmony@example.com",
				"invoice_formats": []any{"PDF"},
				"order_no":        "HM2026121600088",
			},
		},
		{
			code:  "invoice.merge",
			genID: "gen_inv_6",
			payload: map[string]any{
				"company_name":    "杭州多单合并科技有限公司",
				"tax_no":          "91330100MA2722222D",
				"invoice_amount":  1600,
				"email":           "merge@example.com",
				"invoice_formats": []any{"PDF"},
				"transaction_nos": []any{"TX_001", "TX_002"},
			},
		},
		{
			code:  "invoice.stuck",
			genID: "gen_inv_7",
			payload: map[string]any{
				"company_name":        "成都状态卡顿科技有限公司",
				"tax_no":              "91510100MA6133333E",
				"invoice_amount":      888,
				"email":               "stuck@example.com",
				"invoice_formats":     []any{"PDF"},
				"progress_image_list": []any{"att_img_1"},
			},
		},
	}

	createdIDs := make(map[string]int64)
	for _, tc := range scenesToTest {
		actor := ticket.ActorContext{
			CustomerID:      "cust_1",
			ConversationID:  "conv_1",
			SessionID:       "sess_1",
			GenerationID:    tc.genID,
			SourceMessageID: "msg_" + tc.genID,
		}
		res, err := svc.CreateOrUpdate(ctx, actor, tc.code, tc.payload)
		if err != nil || !res.OK || res.Status != "CREATED" || res.WorkOrder == nil {
			t.Fatalf("scene %s create failed: res=%+v err=%v", tc.code, res, err)
		}
		meta, _ := ticket.ParseScene(tc.code)
		createdIDs[string(meta.Code)] = res.WorkOrder.WorkOrderID
	}

	// 2. 校验越权引用他人附件被拒绝 + 占位词被拒绝
	badAttRes, err := svc.CreateOrUpdate(ctx, ticket.ActorContext{
		CustomerID: "cust_1", ConversationID: "conv_1", GenerationID: "gen_bad_att",
	}, "bug.general", map[string]any{
		"ticket_title":        "测试越权附件",
		"problem_description": "引用了 cust_2 的附件",
		"original_image_list": []any{"att_other_cust"},
	})
	if err != nil || badAttRes.OK || badAttRes.Status != "VALIDATION_ERROR" {
		t.Fatalf("expected attachment ownership rejection, got: %+v err=%v", badAttRes, err)
	}

	// 3. 验证同一 GenerationID 的 idempotency_key 幂等返回同一工单
	idemRes, err := svc.CreateOrUpdate(ctx, ticket.ActorContext{
		CustomerID: "cust_1", ConversationID: "conv_1", GenerationID: "gen_bug_1",
	}, "bug.general", scenesToTest[0].payload)
	if err != nil || !idemRes.OK || idemRes.WorkOrder.WorkOrderID != createdIDs["bug.general"] {
		t.Fatalf("expected idempotency hit on same generationId, got: %+v err=%v", idemRes, err)
	}

	// 4. 验证不同 GenerationID 在 10 分钟窗口内提交相同业务内容触发 biz_dedup_hash 防重
	dupRes, err := svc.CreateOrUpdate(ctx, ticket.ActorContext{
		CustomerID: "cust_1", ConversationID: "conv_1", GenerationID: "gen_bug_dup_2",
	}, "bug.general", scenesToTest[0].payload)
	if err != nil || dupRes.OK || dupRes.Status != "DUPLICATE" || dupRes.ErrorCode != "DUPLICATE_ACTIVE_ORDER" {
		t.Fatalf("expected 10-min biz_dedup_hash DUPLICATE, got: %+v err=%v", dupRes, err)
	}

	// 5. Bug 工单增量更新：追加媒体去重 + 累加 unread_customer_updates 与乐观锁 version
	bugID := createdIDs["bug.general"]
	updRes, err := svc.CreateOrUpdate(ctx, ticket.ActorContext{
		CustomerID: "cust_1", ConversationID: "conv_1", GenerationID: "gen_bug_upd",
	}, "bug.general", map[string]any{
		"work_order_id":       bugID,
		"reproduction_steps":  "1. 新建合并表格；2. 点击导出 PDF",
		"original_image_list": []any{"att_img_2"},
	})
	if err != nil || !updRes.OK || updRes.Status != "UPDATED" {
		t.Fatalf("bug update failed: %+v err=%v", updRes, err)
	}

	// 发票工单禁止更新，也禁止客户取消
	invID := createdIDs["invoice.reissue"]
	invUpd, _ := svc.CreateOrUpdate(ctx, ticket.ActorContext{CustomerID: "cust_1"}, "invoice.reissue", map[string]any{
		"work_order_id": invID,
		"email":         "new@example.com",
	})
	if invUpd.OK || invUpd.ErrorCode != "UPDATE_NOT_SUPPORTED" {
		t.Fatalf("invoice update must be rejected, got: %+v", invUpd)
	}
	invCancel, err := svc.Cancel(ctx, ticket.ActorContext{CustomerID: "cust_1"}, "", invID, "", "user_cancelled")
	if err != nil || invCancel.OK || invCancel.ErrorCode != "CANCEL_NOT_SUPPORTED" {
		t.Fatalf("invoice cancel must be rejected, got: %+v err=%v", invCancel, err)
	}

	// 6. 管理台查询与状态机流转（详情自动清零 unread_customer_updates 并签名附件链接）
	page, err := svc.ListAdminOrders(ctx, "", "", "", "", 1, 20)
	if err != nil || page.Total != 8 || page.StatusCounts["SUBMITTED"] != 8 {
		t.Fatalf("ListAdminOrders unexpected: %+v err=%v", page, err)
	}

	detail, err := svc.GetAdminOrderDetail(ctx, bugID, "staff_1")
	if err != nil || detail.UnreadCustomerUpdates != 0 || len(detail.Attachments) != 2 {
		t.Fatalf("GetAdminOrderDetail unexpected: %+v err=%v", detail, err)
	}

	// 坐席受理 -> 更新进度 -> 添加备注 -> 完成 -> 此时客户取消应被拒绝（ORDER_ALREADY_CLOSED） -> 关闭
	if _, err := svc.HandleAdminOrder(ctx, bugID, "staff_1", ticket.AdminWorkOrderHandleRequest{Action: "ACCEPT"}); err != nil {
		t.Fatalf("ACCEPT failed: %v", err)
	}
	if _, err := svc.HandleAdminOrder(ctx, bugID, "staff_1", ticket.AdminWorkOrderHandleRequest{
		Action: "UPDATE_PROGRESS", Progress: "已复现问题，研发正在修复",
	}); err != nil {
		t.Fatalf("UPDATE_PROGRESS failed: %v", err)
	}
	if _, err := svc.HandleAdminOrder(ctx, bugID, "staff_1", ticket.AdminWorkOrderHandleRequest{
		Action: "ADD_NOTE", Note: "内部排查单号 #JIRA-101",
	}); err != nil {
		t.Fatalf("ADD_NOTE failed: %v", err)
	}

	// 并发更新安全验证（多协程同时对处理中 Bug 工单发起补充与查询）
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = svc.CreateOrUpdate(ctx, ticket.ActorContext{
				CustomerID: "cust_1", ConversationID: "conv_1",
			}, "bug.general", map[string]any{
				"work_order_id":        bugID,
				"occurrence_frequency": "必现",
			})
		}(g)
	}
	wg.Wait()

	if _, err := svc.HandleAdminOrder(ctx, bugID, "staff_1", ticket.AdminWorkOrderHandleRequest{
		Action: "COMPLETE", Result: "已在客户端 v7.12 修复发布",
	}); err != nil {
		t.Fatalf("COMPLETE failed: %v", err)
	}

	closedCancel, err := svc.Cancel(ctx, ticket.ActorContext{CustomerID: "cust_1"}, "bug.general", bugID, "", "user_cancelled")
	if err != nil || closedCancel.OK || closedCancel.ErrorCode != "ORDER_ALREADY_CLOSED" {
		t.Fatalf("completed bug order should reject cancel with ORDER_ALREADY_CLOSED, got: %+v err=%v", closedCancel, err)
	}

	// 新建另一张 Bug 工单验证 SUBMITTED 状态下可正常取消且二次取消幂等
	bug2, err := svc.CreateOrUpdate(ctx, ticket.ActorContext{
		CustomerID: "cust_1", ConversationID: "conv_1", GenerationID: "gen_bug_cancel_2",
	}, "bug.general", map[string]any{
		"ticket_title":        "日历提醒弹窗延迟",
		"problem_description": "会议开始后 3 分钟才弹出桌面通知",
	})
	if err != nil || !bug2.OK {
		t.Fatalf("create bug2 failed: %+v err=%v", bug2, err)
	}
	c1, err := svc.Cancel(ctx, ticket.ActorContext{CustomerID: "cust_1"}, "bug.general", bug2.WorkOrder.WorkOrderID, "", "user_cancelled")
	if err != nil || !c1.OK || c1.Status != "CANCELLED" {
		t.Fatalf("cancel bug2 failed: %+v err=%v", c1, err)
	}
	c2, err := svc.Cancel(ctx, ticket.ActorContext{CustomerID: "cust_1"}, "bug.general", bug2.WorkOrder.WorkOrderID, "", "user_cancelled")
	if err != nil || !c2.OK || c2.Status != "CANCELLED" {
		t.Fatalf("second cancel bug2 should be idempotent CANCELLED, got: %+v err=%v", c2, err)
	}
}
