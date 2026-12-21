package faq

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AdminPage 分页查询后台 FAQ 词条与待复核列表（列表不加载 variants）。
func (s *Service) AdminPage(ctx context.Context, q AdminFAQQuery) (*PageResponse, error) {
	page, size, offset := pagination(q.Page, q.Size)
	tx := s.db.WithContext(ctx).Model(&model.FAQItem{})
	if p := strings.TrimSpace(q.Product); p != "" {
		tx = tx.Where("product = ?", p)
	}
	if st := strings.TrimSpace(q.Status); st != "" {
		tx = tx.Where("status = ?", strings.ToUpper(st))
	}
	if q.NeedReview != nil {
		tx = tx.Where("need_review = ?", *q.NeedReview)
	}
	if flag := strings.TrimSpace(q.QualityFlag); flag != "" {
		tx = tx.Where(
			"quality_flags = ? OR quality_flags LIKE ? OR quality_flags LIKE ? OR quality_flags LIKE ?",
			flag, flag+",%", "%,"+flag, "%,"+flag+",%",
		)
	}
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		like := "%" + kw + "%"
		tx = tx.Where("question LIKE ? OR answer_short LIKE ? OR keywords LIKE ? OR faq_id LIKE ?", like, like, like, like)
	}
	if start := parseStartTime(q.SourceUpdatedStart); start != nil {
		tx = tx.Where("source_updated_at >= ?", *start)
	}
	if end := parseEndTime(q.SourceUpdatedEnd); end != nil {
		tx = tx.Where("source_updated_at <= ?", *end)
	}

	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return nil, err
	}

	items := make([]ItemResponse, 0)
	if total > 0 {
		var rows []model.FAQItem
		if err := tx.Order("priority DESC, updated_at DESC, id DESC").
			Offset(offset).
			Limit(size).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			items = append(items, toItemResponse(r, nil))
		}
	}

	return &PageResponse{
		Total: total,
		Page:  page,
		Size:  size,
		Items: items,
	}, nil
}

// ListProducts 返回去重排序后的非空产品分类列表。
func (s *Service) ListProducts(ctx context.Context) ([]string, error) {
	products := make([]string, 0)
	if err := s.db.WithContext(ctx).
		Model(&model.FAQItem{}).
		Where("product IS NOT NULL AND product <> ''").
		Distinct("product").
		Order("product ASC").
		Pluck("product", &products).Error; err != nil {
		return nil, err
	}
	return products, nil
}

// AdminGet 读取同一版本的标准问和同义问。
func (s *Service) AdminGet(ctx context.Context, faqID string) (*ItemResponse, error) {
	var response *ItemResponse
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row, err := requireFAQItem(tx, faqID)
		if err != nil {
			return err
		}
		response, err = withVariants(tx, *row)
		return err
	})
	return response, err
}

func withVariants(tx *gorm.DB, row model.FAQItem) (*ItemResponse, error) {
	var variants []model.FAQVariant
	if err := tx.Where("faq_id = ?", row.FAQID).Order("id ASC").Find(&variants).Error; err != nil {
		return nil, err
	}
	item := toItemResponse(row, variants)
	return &item, nil
}

func requireFAQItem(tx *gorm.DB, faqID string) (*model.FAQItem, error) {
	faqID = strings.TrimSpace(faqID)
	if faqID == "" {
		return nil, errcode.IllegalParam("FAQ 编号不能为空")
	}
	var row model.FAQItem
	err := tx.Where("faq_id = ?", faqID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errcode.IllegalParam("FAQ 不存在")
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// AdminSave 创建或整体替换词条和同义问。编辑时只覆盖允许修改的字段，保留来源及未传入的审核属性。
func (s *Service) AdminSave(ctx context.Context, req AdminFAQSaveRequest, operatorID string) (*ItemResponse, error) {
	req.Question = strings.TrimSpace(req.Question)
	req.AnswerShort = strings.TrimSpace(req.AnswerShort)
	norm := faqengine.Normalize(req.Question)
	if norm == "" {
		return nil, errcode.IllegalParam("标准问不能为空")
	}
	if req.AnswerShort == "" {
		return nil, errcode.IllegalParam("短答案不能为空")
	}

	req.Product = strings.TrimSpace(req.Product)
	id := strings.TrimSpace(req.FAQID)
	create := id == ""
	if create {
		id = faqengine.ManualFAQID(req.Product, norm)
	}
	now := time.Now()
	variants := buildVariantModels(id, norm, req.Variants, now)
	row := &model.FAQItem{FAQID: id, Source: "MANUAL", CreatedAt: now}
	err := s.changeIndex(ctx, func(tx *gorm.DB) error {
		if !create {
			existing, err := requireFAQItem(tx.Clauses(clause.Locking{Strength: "UPDATE"}), id)
			if err != nil {
				return err
			}
			row = existing
		}
		if err := req.apply(row, norm, now); err != nil {
			return err
		}
		return saveFAQItem(tx, row, variants, create)
	})
	if err != nil {
		return nil, err
	}
	response := toItemResponse(*row, variants)
	return &response, nil
}

func (req AdminFAQSaveRequest) apply(row *model.FAQItem, norm string, now time.Time) error {
	status, err := normalizeFAQStatus(cmp.Or(strings.TrimSpace(req.Status), row.Status))
	if err != nil {
		return err
	}
	row.Product, row.Module = req.Product, strings.TrimSpace(req.Module)
	row.Question, row.QuestionNorm = req.Question, norm
	row.AnswerShort, row.AnswerDetail = req.AnswerShort, strings.TrimSpace(req.AnswerDetail)
	row.Keywords = strings.TrimSpace(req.Keywords)
	row.SourceURL = strings.TrimSpace(req.SourceURL)
	row.SourceArticle = strings.TrimSpace(req.SourceArticle)
	row.SourceVersion = strings.TrimSpace(req.SourceVersion)
	if req.Priority != nil {
		row.Priority = *req.Priority
	}
	if req.QualityFlags != nil {
		row.QualityFlags = strings.TrimSpace(*req.QualityFlags)
	}
	if req.NeedReview != nil {
		row.NeedReview = *req.NeedReview
	}
	setStatus(row, status, now)

	return nil
}

func saveFAQItem(tx *gorm.DB, row *model.FAQItem, variants []model.FAQVariant, create bool) error {
	var conflicts int64
	if err := tx.Model(&model.FAQItem{}).Where("product = ? AND question_norm = ? AND faq_id <> ?", row.Product, row.QuestionNorm, row.FAQID).
		Count(&conflicts).Error; err != nil {
		return err
	}
	if conflicts > 0 {
		return errcode.IllegalParam("同一产品下已存在相同问题")
	}
	var err error
	if create {
		err = tx.Create(row).Error
	} else {
		err = tx.Model(row).Select("product", "module", "question", "question_norm", "answer_short", "answer_detail",
			"keywords", "source_url", "source_article", "source_version", "priority", "quality_flags", "need_review", "status", "updated_at").
			Updates(row).Error
	}
	if isUniqueViolation(err) {
		return errcode.IllegalParam("同一产品下已存在相同问题")
	}
	if err != nil {
		return err
	}
	if !create {
		if err := tx.Where("faq_id = ?", row.FAQID).Delete(&model.FAQVariant{}).Error; err != nil {
			return err
		}
	}
	if len(variants) > 0 {
		return tx.CreateInBatches(&variants, 100).Error
	}
	return nil
}

func normalizeFAQStatus(raw string) (string, error) {
	val := strings.ToUpper(strings.TrimSpace(raw))
	if val == "" {
		val = "ENABLED"
	}
	if val != "ENABLED" && val != "DISABLED" {
		return "", errcode.IllegalParam("状态只能是 ENABLED 或 DISABLED")
	}
	return val, nil
}

func buildVariantModels(faqID, mainQuestionNorm string, rawVariants []string, now time.Time) []model.FAQVariant {
	if len(rawVariants) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rawVariants))
	out := make([]model.FAQVariant, 0, len(rawVariants))
	for _, raw := range rawVariants {
		q := strings.TrimSpace(raw)
		norm := faqengine.Normalize(q)
		if norm == "" || norm == mainQuestionNorm {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, model.FAQVariant{
			VariantID:    faqengine.VariantID(faqID, norm),
			FAQID:        faqID,
			Question:     q,
			QuestionNorm: norm,
			VariantType:  "MANUAL",
			Weight:       50,
			Source:       "MANUAL",
			Status:       "ENABLED",
			CreatedAt:    now,
			UpdatedAt:    now,
		})
	}
	return out
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate")
}
