package faq_test

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/faq"
	"gorm.io/gorm"
)

func TestDraftReviewPublishFeedbackAndLogs(t *testing.T) {
	s, env := newTestFAQService(t)
	ctx := t.Context()
	raw := []byte("question,answer_short,variants,quality_flags,status,product\n如何共享文档权限,点分享,文档怎么分享|文档怎么分享？,\"STALE,OTHER\",DRAFT,云文档\n")
	if _, err := s.AdminImportCSV(ctx, raw, "admin"); err != nil {
		t.Fatal(err)
	}
	needsReview := true
	page, err := s.AdminPage(ctx, faq.AdminFAQQuery{NeedReview: &needsReview, QualityFlag: "STALE"})
	if err != nil || page.Total != 1 || page.Items[0].SourceFAQID != nil || page.Items[0].Status != "DISABLED" || page.Items[0].Variants == nil {
		t.Fatalf("draft: %+v %v", page, err)
	}
	id := page.Items[0].FAQID
	if d, _ := s.GetEnabledByID(ctx, id); d != nil {
		t.Fatal("draft visible to customers")
	}
	before := s.Version()
	n, err := s.AdminBatchReview(ctx, []string{id, " " + id + " ", ""}, "enabled", "admin")
	if err != nil || n != 1 || s.Version() != before+1 {
		t.Fatalf("review: count=%d err=%v", n, err)
	}
	item, err := s.AdminGet(ctx, id)
	if err != nil || item.QualityFlags != "OTHER" || item.NeedReview || len(item.Variants) != 1 {
		t.Fatalf("published: %+v %v", item, err)
	}
	d, err := s.MatchQuestion(ctx, "conv", "user", "文档怎么分享", "云文档")
	if err != nil || !d.DirectHit || d.MatchedFAQ.FAQID != id {
		t.Fatalf("match: %+v %v", d, err)
	}
	s.FlushQueryLogs()
	logs, err := s.AdminQueryLogs(ctx, faq.AdminQueryLogFilter{MatchType: "exact", FAQKeyword: "共享", CustomerID: "user"})
	if err != nil || logs.Total != 1 || logs.Items[0].MatchedFAQID == nil || *logs.Items[0].MatchedFAQID != id ||
		logs.Items[0].MatchedQuestion == nil || *logs.Items[0].MatchedQuestion != item.Question {
		t.Fatalf("query logs: %+v %v", logs, err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.RecordFeedback(ctx, "user", "message", id, true); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := s.RecordFeedback(ctx, "user", "message", id, false); err != nil {
		t.Fatal(err)
	}
	feedback, err := s.AdminFeedbackPage(ctx, faq.AdminFeedbackFilter{})
	if err != nil || feedback.Total != 1 || feedback.Items[0].FAQID != id || feedback.Items[0].Helpful || feedback.Items[0].FAQQuestion != item.Question {
		t.Fatalf("feedback: %+v %v", feedback, err)
	}
	if _, err := s.AdminSave(ctx, faq.AdminFAQSaveRequest{Product: item.Product, Question: item.Question, AnswerShort: "重复"}, "admin"); err == nil {
		t.Fatal("duplicate question accepted")
	}
	if err := env.DB.Where("faq_id = ? AND source_faq_id IS NULL", id).Take(&model.FAQItem{}).Error; err != nil {
		t.Fatal(err)
	}
}

func TestImportValidationAndAtomicRollback(t *testing.T) {
	s, env := newTestFAQService(t)
	ctx := t.Context()
	preview, err := s.AdminImportPreview(ctx, []byte("question,answer_short\n"+strings.Repeat(",bad\n", 60)+strings.Repeat("valid,answer\n", 12)))
	if err != nil || preview.Total != 72 || preview.Valid != 12 || preview.Invalid != 60 || len(preview.Errors) != 50 || len(preview.Samples) != 10 {
		t.Fatalf("preview counts or caps: %+v %v", preview, err)
	}
	version := s.Version()
	injected := errors.New("version write rejected")
	if err := env.DB.Callback().Create().Before("gorm:create").Register("test:fail_version", func(tx *gorm.DB) {
		if tx.Statement.Table == "faq_index_state" {
			tx.AddError(injected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	raw := []byte("question,answer_short,variants\n如何开通审批,联系管理员,设置审批\n")
	if _, err := s.AdminImportCSV(ctx, raw, "admin"); !errors.Is(err, injected) {
		t.Fatalf("import: %v", err)
	}
	for _, table := range []any{&model.FAQItem{}, &model.FAQVariant{}} {
		var count int64
		if err := env.DB.Model(table).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("partial import %T: %d %v", table, count, err)
		}
	}
	if s.Version() != version {
		t.Fatal("published an uncommitted version")
	}
}
