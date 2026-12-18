package faq_test

import (
	"context"
	"testing"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/faq"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func newTestFAQService(t *testing.T) (*faq.Service, *testutil.Env) {
	t.Helper()
	env := testutil.NewEnv(t)
	if sqlDB, err := env.DB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	cfg := config.FAQConfig{
		Enabled:                 true,
		SuggestionsLimit:        6,
		TopK:                    10,
		MinExactLength:          4,
		HighScore:               2.5,
		LowScore:                1.2,
		HighMargin:              0.5,
		LowMargin:               0.15,
		MinCoverage:             0.35,
		MinCharSim:              0.2,
		RagBridgeLimit:          3,
		QueryLogEnabled:         true,
		LogRawQuestion:          true,
		QueryLogRetentionDays:   7,
		HotEnabled:              true,
		HotFirstScreenSlots:     2,
		HotTTLDays:              7,
		HotTopLimit:             10,
		NegativeCacheEnabled:    true,
		NegativeCacheTTLSeconds: 60,
		HitCacheEnabled:         true,
		HitCacheTTLSeconds:      120,
		LocalCacheMaxSize:       64,
	}
	svc := faq.NewService(env.DB, env.RDB, cfg, "")
	t.Cleanup(func() { svc.Close() })
	return svc, env
}

func TestFAQServiceLifecycleCacheHotRankingAndCSVImport(t *testing.T) {
	svc, env := newTestFAQService(t)
	ctx := context.Background()

	// 1. 新增词条并自动刷新内存 Bleve 快照
	saved, err := svc.AdminSave(ctx, faq.AdminFAQSaveRequest{
		Product:      "飞书日历",
		Module:       "订阅共享",
		Question:     "如何共享公共日历给部门同事？",
		AnswerShort:  "在日历设置中选择共享权限并添加部门成员。",
		AnswerDetail: "打开飞书日历 -> 点击公共日历右侧三点 -> 选择分享与权限 -> 添加部门。",
		Keywords:     "公共日历 共享 部门",
		Status:       "ENABLED",
		Variants:     []string{"公共日历怎么分享给同事"},
	}, "admin_1")
	if err != nil || saved.FAQID == "" {
		t.Fatalf("AdminSave failed: %v", err)
	}

	// 2. CSV 预览与原子批量导入（含脏行拦截校验 + 干净 CSV 导入）
	dirtyCSV := "question,answer_short,answer_detail,product,module,keywords,variants\n" +
		"如何导出飞书考勤月报？,进入假勤管理后台点击月度汇总导出 Excel。,步骤1：打开假勤管理后台；步骤2：导出报表。,飞书假勤,考勤报表,考勤 月报 导出,考勤报表怎么下载|月报导出方法\n" +
		",缺少问题的无效行,,,,,\n"

	preview, err := svc.AdminImportPreview(ctx, []byte(dirtyCSV))
	if err != nil || preview.Total != 2 || preview.Valid != 1 || preview.Invalid != 1 {
		t.Fatalf("AdminImportPreview unexpected: %+v err=%v", preview, err)
	}
	if _, err := svc.AdminImportCSV(ctx, []byte(dirtyCSV), "admin_1"); err == nil {
		t.Fatal("expected AdminImportCSV to reject CSV containing invalid rows")
	}

	cleanCSV := "question,answer_short,answer_detail,product,module,keywords,variants\n" +
		"如何导出飞书考勤月报？,进入假勤管理后台点击月度汇总导出 Excel。,步骤1：打开假勤管理后台；步骤2：导出报表。,飞书假勤,考勤报表,考勤 月报 导出,考勤报表怎么下载|月报导出方法\n"
	impRes, err := svc.AdminImportCSV(ctx, []byte(cleanCSV), "admin_1")
	if err != nil || impRes.Imported != 1 {
		t.Fatalf("AdminImportCSV unexpected: %+v err=%v", impRes, err)
	}

	// 3. 首次匹配命中 EXACT 并写入 L1 + Redis L2 缓存，二次匹配走 CACHE
	d1, err := svc.MatchQuestion(ctx, "conv_1", "cust_1", "公共日历怎么分享给同事", "")
	if err != nil || !d1.DirectHit || d1.MatchedFAQ.FAQID != saved.FAQID {
		t.Fatalf("first MatchQuestion failed: %+v err=%v", d1, err)
	}
	d2, err := svc.MatchQuestion(ctx, "conv_1", "cust_1", "公共日历怎么分享给同事", "")
	if err != nil || !d2.DirectHit || d2.MatchType != "CACHE" {
		t.Fatalf("second MatchQuestion should hit CACHE, got: %+v err=%v", d2, err)
	}

	// 4. 负缓存验证
	miss1, err := svc.MatchQuestion(ctx, "conv_1", "cust_1", "完全无关的量子力学超弦方程推导", "")
	if err != nil || miss1.DirectHit {
		t.Fatalf("expected MISS, got: %+v err=%v", miss1, err)
	}
	miss2, err := svc.MatchQuestion(ctx, "conv_1", "cust_1", "完全无关的量子力学超弦方程推导", "")
	if err != nil || miss2.DirectHit || miss2.MatchType != "MISS" {
		t.Fatalf("expected cached MISS, got: %+v err=%v", miss2, err)
	}

	// 5. 热门点击排行与推荐置顶 + 点赞反馈
	for i := 0; i < 3; i++ {
		_, _ = svc.GetEnabledByID(ctx, saved.FAQID)
	}
	suggs, err := svc.Suggestions(ctx, "", 5)
	if err != nil || len(suggs) < 2 || suggs[0].FAQID != saved.FAQID {
		t.Fatalf("expected hot-clicked FAQ ranked first, got: %+v err=%v", suggs, err)
	}

	if err := svc.RecordFeedback(ctx, "cust_1", "msg_1", saved.FAQID, true); err != nil {
		t.Fatalf("RecordFeedback: %v", err)
	}
	fbPage, err := svc.AdminFeedbackPage(ctx, faq.AdminFeedbackFilter{Page: 1, Size: 10})
	if err != nil || fbPage.Total != 1 || !fbPage.Items[0].Helpful {
		t.Fatalf("AdminFeedbackPage unexpected: %+v err=%v", fbPage, err)
	}

	// 6. 定时任务脚本处理器执行验证，随后关闭服务确保异步 query_log 刷盘落库
	handlers := svc.ScheduleHandlers()
	if len(handlers) != 2 {
		t.Fatalf("expected 2 schedule handlers, got %d", len(handlers))
	}
	for _, h := range handlers {
		if _, err := h.Execute(ctx); err != nil {
			t.Fatalf("schedule handler %s failed: %v", h.ScriptCode(), err)
		}
	}

	svc.Close()
	var logCnt int64
	env.DB.Model(&model.FAQQueryLog{}).Count(&logCnt)
	if logCnt == 0 {
		t.Fatal("expected async faq_query_log records persisted")
	}
}
