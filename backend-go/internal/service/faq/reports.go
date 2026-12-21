package faq

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func pagination(page, size int) (int, int, int) {
	size = min(positive(size, 20), 100)
	page = max(page, 1)
	return page, size, min(page-1, math.MaxInt/size) * size
}

// RecordFeedback 使用 (message_id, customer_id) 唯一键覆盖评价，保留首次反馈的 ID 和时间。
func (s *Service) RecordFeedback(ctx context.Context, customerID, messageID, faqID string, helpful bool) error {
	customerID, messageID, faqID = strings.TrimSpace(customerID), strings.TrimSpace(messageID), strings.TrimSpace(faqID)
	if customerID == "" || messageID == "" || faqID == "" {
		return errcode.IllegalParam("FAQ 反馈缺少必要字段")
	}
	row := model.FAQFeedback{FeedbackID: ids.NewID(), FAQID: faqID, MessageID: messageID, CustomerID: customerID, CreatedAt: time.Now()}
	if helpful {
		row.Helpful = 1
	}
	db := s.db.WithContext(ctx)
	if db.Dialector.Name() == "sqlite" {
		// SQLite 的模型迁移不含 MySQL 的组合唯一键，先取得写事务再判断是否新增。
		return db.Transaction(func(tx *gorm.DB) error {
			res := tx.Model(&model.FAQFeedback{}).Where("message_id = ? AND customer_id = ?", messageID, customerID).
				Updates(map[string]any{"faq_id": faqID, "helpful": row.Helpful})
			if res.Error != nil || res.RowsAffected != 0 {
				return res.Error
			}
			return tx.Create(&row).Error
		})
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "message_id"}, {Name: "customer_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"faq_id", "helpful"}),
	}).Create(&row).Error
}

// AdminQueryLogs 分页查询后台 FAQ 查询日志（LEFT JOIN faq_item 关联标准问）。
func (s *Service) AdminQueryLogs(ctx context.Context, q AdminQueryLogFilter) (*QueryLogPageResponse, error) {
	page, size, offset := pagination(q.Page, q.Size)
	base := s.db.WithContext(ctx).
		Table("faq_query_log l").
		Joins("LEFT JOIN faq_item i ON l.matched_faq_id = i.faq_id")

	if cid := strings.TrimSpace(q.CustomerID); cid != "" {
		base = base.Where("l.customer_id LIKE ?", "%"+cid+"%")
	}
	if mt := strings.TrimSpace(q.MatchType); mt != "" {
		base = base.Where("l.match_type = ?", strings.ToUpper(mt))
	}
	if rq := strings.TrimSpace(q.RawQuestion); rq != "" {
		base = base.Where("l.raw_question LIKE ?", "%"+rq+"%")
	}
	if fk := strings.TrimSpace(q.FAQKeyword); fk != "" {
		like := "%" + fk + "%"
		base = base.Where("(i.question LIKE ? OR l.matched_faq_id LIKE ?)", like, like)
	}
	if st := parseStartTime(q.StartTime); st != nil {
		base = base.Where("l.created_at >= ?", *st)
	}
	if et := parseEndTime(q.EndTime); et != nil {
		base = base.Where("l.created_at <= ?", *et)
	}

	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, err
	}

	items := make([]QueryLogResponse, 0)
	if total > 0 {
		err := base.Select("l.query_id, l.conversation_id, l.customer_id, l.raw_question, l.matched_faq_id, i.question AS matched_question, l.match_type, l.latency_ms, l.created_at").
			Order("l.id DESC").Offset(offset).Limit(size).Scan(&items).Error
		if err != nil {
			return nil, err
		}
	}
	return &QueryLogPageResponse{Total: total, Page: page, Size: size, Items: items}, nil
}

// AdminFeedbackPage 分页查询后台 FAQ 用户有用/无用评价。
func (s *Service) AdminFeedbackPage(ctx context.Context, q AdminFeedbackFilter) (*FeedbackPageResponse, error) {
	page, size, offset := pagination(q.Page, q.Size)
	base := s.db.WithContext(ctx).
		Table("faq_feedback f").
		Joins("LEFT JOIN faq_item i ON f.faq_id = i.faq_id")

	if p := strings.TrimSpace(q.Product); p != "" {
		base = base.Where("i.product = ?", p)
	}
	if q.Helpful != nil {
		base = base.Where("f.helpful = ?", *q.Helpful)
	}
	if cid := strings.TrimSpace(q.CustomerID); cid != "" {
		base = base.Where("f.customer_id LIKE ?", "%"+cid+"%")
	}
	if fk := strings.TrimSpace(q.FAQKeyword); fk != "" {
		like := "%" + fk + "%"
		base = base.Where("(i.question LIKE ? OR f.faq_id LIKE ?)", like, like)
	}
	if st := parseStartTime(q.StartTime); st != nil {
		base = base.Where("f.created_at >= ?", *st)
	}
	if et := parseEndTime(q.EndTime); et != nil {
		base = base.Where("f.created_at <= ?", *et)
	}

	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, err
	}

	items := make([]FeedbackResponse, 0)
	if total > 0 {
		err := base.Select("f.feedback_id, f.faq_id, COALESCE(i.question, '') AS faq_question, COALESCE(i.product, '') AS product, f.customer_id, f.helpful, f.created_at").
			Order("f.id DESC").Offset(offset).Limit(size).Scan(&items).Error
		if err != nil {
			return nil, err
		}
	}
	return &FeedbackPageResponse{Total: total, Page: page, Size: size, Items: items}, nil
}

func parseStartTime(raw string) *time.Time {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	if len(text) <= 10 {
		if t, err := time.ParseInLocation("2006-01-02", text, time.Local); err == nil {
			return &t
		}
		return nil
	}
	norm := strings.ReplaceAll(text, "T", " ")
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", norm, time.Local); err == nil {
		return &t
	}
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return &t
	}
	return nil
}

func parseEndTime(raw string) *time.Time {
	t := parseStartTime(raw)
	if t != nil && len(strings.TrimSpace(raw)) == len(time.DateOnly) {
		end := t.AddDate(0, 0, 1).Add(-time.Nanosecond)
		return &end
	}
	return t
}
