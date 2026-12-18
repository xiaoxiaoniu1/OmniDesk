package faq

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	maxAdminPageSize     = 100
	maxCSVPreviewErrors  = 50
	maxCSVPreviewSamples = 10
)

// AdminPage 分页查询后台 FAQ 词条与待复核列表（列表不加载 variants）。
func (s *Service) AdminPage(ctx context.Context, q AdminFAQQuery) (*PageResponse, error) {
	page := max(1, q.Page)
	size := clamp(q.Size, 1, maxAdminPageSize)
	if q.Size <= 0 {
		size = 20
	}
	offset := (page - 1) * size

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

// AdminGet 读取单条 FAQ 详情及其全部同义问。
func (s *Service) AdminGet(ctx context.Context, faqID string) (*ItemResponse, error) {
	row, err := s.requireFAQItem(ctx, faqID)
	if err != nil {
		return nil, err
	}
	var variants []model.FAQVariant
	if err := s.db.WithContext(ctx).
		Where("faq_id = ?", row.FAQID).
		Order("id ASC").
		Find(&variants).Error; err != nil {
		return nil, err
	}
	resp := toItemResponse(*row, variants)
	return &resp, nil
}

// AdminSave 新建或编辑 FAQ 词条及整组同义问，并递增索引版本号触发热更新。
func (s *Service) AdminSave(ctx context.Context, req AdminFAQSaveRequest, operatorID string) (*ItemResponse, error) {
	// 1. 校验必填标准问与短答案
	question := strings.TrimSpace(req.Question)
	questionNorm := faqengine.Normalize(question)
	if questionNorm == "" {
		return nil, errcode.IllegalParam("标准问不能为空")
	}
	answerShort := strings.TrimSpace(req.AnswerShort)
	if answerShort == "" {
		return nil, errcode.IllegalParam("短答案不能为空")
	}

	isCreate := strings.TrimSpace(req.FAQID) == ""
	var row model.FAQItem
	if !isCreate {
		existing, err := s.requireFAQItem(ctx, req.FAQID)
		if err != nil {
			return nil, err
		}
		row = *existing
	}

	rawStatus := strings.TrimSpace(req.Status)
	if rawStatus == "" {
		rawStatus = row.Status
	}
	status, err := normalizeFAQStatus(rawStatus)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	product := strings.TrimSpace(req.Product)
	if isCreate {
		row.FAQID = faqengine.ManualFAQID(product, questionNorm)
		row.Source = "MANUAL"
		row.SourceFAQID = nil
		row.CreatedAt = now
	}
	row.Product = product
	row.Module = strings.TrimSpace(req.Module)
	row.Question = question
	row.QuestionNorm = questionNorm
	row.AnswerShort = answerShort
	row.AnswerDetail = strings.TrimSpace(req.AnswerDetail)
	row.Keywords = strings.TrimSpace(req.Keywords)
	row.SourceURL = strings.TrimSpace(req.SourceURL)
	row.SourceArticle = strings.TrimSpace(req.SourceArticle)
	row.SourceVersion = strings.TrimSpace(req.SourceVersion)

	flags := row.QualityFlags
	if req.QualityFlags != nil {
		flags = strings.TrimSpace(*req.QualityFlags)
	}
	needReview := !isCreate && row.NeedReview
	if req.NeedReview != nil {
		needReview = *req.NeedReview
	}
	if status == "ENABLED" {
		needReview = false
		flags = stripQualityFlag(flags, "STALE")
	}
	row.QualityFlags = flags
	if req.Priority != nil {
		row.Priority = *req.Priority
	}
	row.Status = status
	row.NeedReview = needReview
	row.UpdatedAt = now

	variants := buildVariantModels(row.FAQID, row.QuestionNorm, req.Variants, now)

	// 2. 同一产品同归一化问题唯一冲突校验与事务落库
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var conflict model.FAQItem
		cErr := tx.Where("product = ? AND question_norm = ? AND faq_id <> ?", row.Product, row.QuestionNorm, row.FAQID).
			First(&conflict).Error
		if cErr == nil {
			return errcode.IllegalParam("同一产品下已存在相同问题")
		}
		if !errors.Is(cErr, gorm.ErrRecordNotFound) {
			return cErr
		}

		if isCreate {
			var dupID model.FAQItem
			if dErr := tx.Where("faq_id = ?", row.FAQID).First(&dupID).Error; dErr == nil {
				return errcode.IllegalParam("同一产品下已存在相同问题")
			}
			if err := tx.Create(&row).Error; err != nil {
				if isUniqueViolation(err) {
					return errcode.IllegalParam("同一产品下已存在相同问题")
				}
				return err
			}
		} else {
			if err := tx.Model(&model.FAQItem{}).
				Where("faq_id = ?", row.FAQID).
				Updates(map[string]any{
					"product":        row.Product,
					"module":         row.Module,
					"question":       row.Question,
					"question_norm":  row.QuestionNorm,
					"answer_short":   row.AnswerShort,
					"answer_detail":  row.AnswerDetail,
					"keywords":       row.Keywords,
					"source_url":     row.SourceURL,
					"source_article": row.SourceArticle,
					"source_version": row.SourceVersion,
					"quality_flags":  row.QualityFlags,
					"priority":       row.Priority,
					"status":         row.Status,
					"need_review":    row.NeedReview,
					"updated_at":     now,
				}).Error; err != nil {
				if isUniqueViolation(err) {
					return errcode.IllegalParam("同一产品下已存在相同问题")
				}
				return err
			}
		}

		if err := tx.Where("faq_id = ?", row.FAQID).Delete(&model.FAQVariant{}).Error; err != nil {
			return err
		}
		if len(variants) > 0 {
			if err := tx.Create(&variants).Error; err != nil {
				return err
			}
		}
		return s.bumpIndexVersionTx(tx)
	})
	if err != nil {
		return nil, err
	}

	_ = s.RefreshIndexIfChanged(ctx, false)
	return s.AdminGet(ctx, row.FAQID)
}

// AdminChangeStatus 切换单条 FAQ 词条启停状态。
func (s *Service) AdminChangeStatus(ctx context.Context, faqID, status, operatorID string) (*ItemResponse, error) {
	item, err := s.requireFAQItem(ctx, faqID)
	if err != nil {
		return nil, err
	}
	normalized, err := normalizeFAQStatus(status)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{
			"status":     normalized,
			"updated_at": now,
		}
		if normalized == "ENABLED" {
			updates["need_review"] = false
			updates["quality_flags"] = stripQualityFlag(item.QualityFlags, "STALE")
		}
		if err := tx.Model(&model.FAQItem{}).Where("faq_id = ?", item.FAQID).Updates(updates).Error; err != nil {
			return err
		}
		return s.bumpIndexVersionTx(tx)
	})
	if err != nil {
		return nil, err
	}
	_ = s.RefreshIndexIfChanged(ctx, false)
	return s.AdminGet(ctx, item.FAQID)
}

// AdminBatchReview 批量确认有效或停用待复核词条，并清除 need_review 标记。
func (s *Service) AdminBatchReview(ctx context.Context, faqIDs []string, status, operatorID string) (int, error) {
	cleanIDs := dedupStrings(faqIDs)
	if len(cleanIDs) == 0 {
		return 0, errcode.IllegalParam("请至少选择一条词条")
	}
	normalized, err := normalizeFAQStatus(status)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	affected := 0
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []model.FAQItem
		if err := tx.Where("faq_id IN ?", cleanIDs).Find(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			updates := map[string]any{
				"status":      normalized,
				"need_review": false,
				"updated_at":  now,
			}
			if normalized == "ENABLED" {
				updates["quality_flags"] = stripQualityFlag(r.QualityFlags, "STALE")
			}
			res := tx.Model(&model.FAQItem{}).Where("id = ?", r.ID).Updates(updates)
			if res.Error != nil {
				return res.Error
			}
			affected += int(res.RowsAffected)
		}
		return s.bumpIndexVersionTx(tx)
	})
	if err != nil {
		return 0, err
	}
	_ = s.RefreshIndexIfChanged(ctx, false)
	return affected, nil
}

// AdminImportPreview 解析并校验 CSV 内容，仅返回预览统计与最多 10 条样例，不写数据库。
func (s *Service) AdminImportPreview(ctx context.Context, csvBytes []byte) (*ImportPreviewResponse, error) {
	parsed, err := parseFAQCSV(csvBytes)
	if err != nil {
		return nil, err
	}
	return buildImportPreviewResponse(parsed, 0), nil
}

// AdminImportCSV 批量导入 CSV 中的 FAQ 词条与同义问，并递增索引版本。
func (s *Service) AdminImportCSV(ctx context.Context, csvBytes []byte, operatorID string) (*ImportPreviewResponse, error) {
	parsed, err := parseFAQCSV(csvBytes)
	if err != nil {
		return nil, err
	}
	if len(parsed.errors) > 0 {
		limit := min(5, len(parsed.errors))
		return nil, errcode.IllegalParam(strings.Join(parsed.errors[:limit], "；"))
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, row := range parsed.rows {
			it := row.item
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "faq_id"}},
				DoUpdates: clause.AssignmentColumns([]string{
					"source", "source_faq_id", "product", "module",
					"question", "question_norm", "answer_short", "answer_detail",
					"keywords", "source_url", "source_article", "source_article_id",
					"source_updated_at", "source_version", "quality_flags",
					"priority", "status", "need_review", "updated_at",
				}),
			}).Create(&it).Error; err != nil {
				return err
			}
			if err := tx.Where("faq_id = ?", it.FAQID).Delete(&model.FAQVariant{}).Error; err != nil {
				return err
			}
			if len(row.variants) > 0 {
				vars := row.variants
				if err := tx.Create(&vars).Error; err != nil {
					return err
				}
			}
		}
		return s.bumpIndexVersionTx(tx)
	})
	if err != nil {
		return nil, err
	}
	_ = s.RefreshIndexIfChanged(ctx, true)
	return buildImportPreviewResponse(parsed, len(parsed.rows)), nil
}

// AdminRebuildIndex 强制递增版本号并立即重建当前实例 FAQ 内存索引。
func (s *Service) AdminRebuildIndex(ctx context.Context) (*IndexRebuildResponse, error) {
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.bumpIndexVersionTx(tx)
	}); err != nil {
		return nil, err
	}
	if err := s.RefreshIndexIfChanged(ctx, true); err != nil {
		return nil, err
	}
	state, err := s.ensureIndexState(ctx)
	if err != nil {
		return nil, err
	}
	return &IndexRebuildResponse{
		Version:  state.Version,
		DocCount: state.DocCount,
	}, nil
}

// AdminQueryLogs 分页查询后台 FAQ 查询日志（LEFT JOIN faq_item 关联标准问）。
func (s *Service) AdminQueryLogs(ctx context.Context, q AdminQueryLogFilter) (*QueryLogPageResponse, error) {
	page := max(1, q.Page)
	size := clamp(q.Size, 1, maxAdminPageSize)
	if q.Size <= 0 {
		size = 20
	}
	offset := (page - 1) * size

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

	type joinedRow struct {
		QueryID         string
		ConversationID  string
		CustomerID      string
		RawQuestion     string
		MatchedFAQID    *string
		MatchedQuestion *string
		MatchType       string
		LatencyMs       int
		CreatedAt       time.Time
	}

	items := make([]QueryLogResponse, 0)
	if total > 0 {
		var rows []joinedRow
		if err := base.
			Select("l.query_id, l.conversation_id, l.customer_id, l.raw_question, l.matched_faq_id, i.question AS matched_question, l.match_type, l.latency_ms, l.created_at").
			Order("l.id DESC").
			Offset(offset).
			Limit(size).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			items = append(items, QueryLogResponse{
				QueryID:         r.QueryID,
				ConversationID:  r.ConversationID,
				CustomerID:      r.CustomerID,
				RawQuestion:     r.RawQuestion,
				MatchedFAQID:    r.MatchedFAQID,
				MatchedQuestion: r.MatchedQuestion,
				MatchType:       r.MatchType,
				LatencyMs:       r.LatencyMs,
				CreatedAt:       r.CreatedAt,
			})
		}
	}

	return &QueryLogPageResponse{
		Total: total,
		Page:  page,
		Size:  size,
		Items: items,
	}, nil
}

// AdminFeedbackPage 分页查询后台 FAQ 用户有用/无用评价。
func (s *Service) AdminFeedbackPage(ctx context.Context, q AdminFeedbackFilter) (*FeedbackPageResponse, error) {
	page := max(1, q.Page)
	size := clamp(q.Size, 1, maxAdminPageSize)
	if q.Size <= 0 {
		size = 20
	}
	offset := (page - 1) * size

	base := s.db.WithContext(ctx).
		Table("faq_feedback f").
		Joins("LEFT JOIN faq_item i ON f.faq_id = i.faq_id")

	if p := strings.TrimSpace(q.Product); p != "" {
		base = base.Where("i.product = ?", p)
	}
	if q.Helpful != nil {
		h := 0
		if *q.Helpful {
			h = 1
		}
		base = base.Where("f.helpful = ?", h)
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

	type joinedRow struct {
		FeedbackID  string
		FAQID       string
		FAQQuestion string
		Product     string
		CustomerID  string
		Helpful     int8
		CreatedAt   time.Time
	}

	items := make([]FeedbackResponse, 0)
	if total > 0 {
		var rows []joinedRow
		if err := base.
			Select("f.feedback_id, f.faq_id, COALESCE(i.question, '') AS faq_question, COALESCE(i.product, '') AS product, f.customer_id, f.helpful, f.created_at").
			Order("f.id DESC").
			Offset(offset).
			Limit(size).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			items = append(items, FeedbackResponse{
				FeedbackID:  r.FeedbackID,
				FAQID:       r.FAQID,
				FAQQuestion: r.FAQQuestion,
				Product:     r.Product,
				CustomerID:  r.CustomerID,
				Helpful:     r.Helpful == 1,
				CreatedAt:   r.CreatedAt,
			})
		}
	}

	return &FeedbackPageResponse{
		Total: total,
		Page:  page,
		Size:  size,
		Items: items,
	}, nil
}

func (s *Service) requireFAQItem(ctx context.Context, faqID string) (*model.FAQItem, error) {
	faqID = strings.TrimSpace(faqID)
	if faqID == "" {
		return nil, errcode.IllegalParam("FAQ 编号不能为空")
	}
	var row model.FAQItem
	err := s.db.WithContext(ctx).Where("faq_id = ?", faqID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errcode.IllegalParam("FAQ 不存在")
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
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

func stripQualityFlag(flags, target string) string {
	if strings.TrimSpace(flags) == "" {
		return ""
	}
	parts := strings.Split(flags, ",")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t != "" && !strings.EqualFold(t, target) {
			kept = append(kept, t)
		}
	}
	return strings.Join(kept, ",")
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

func toItemResponse(row model.FAQItem, variants []model.FAQVariant) ItemResponse {
	vList := make([]VariantResponse, 0, len(variants))
	for _, v := range variants {
		vList = append(vList, VariantResponse{
			VariantID:    v.VariantID,
			Question:     v.Question,
			QuestionNorm: v.QuestionNorm,
			VariantType:  v.VariantType,
			Weight:       v.Weight,
			Status:       v.Status,
		})
	}
	return ItemResponse{
		FAQID:           row.FAQID,
		Source:          row.Source,
		SourceFAQID:     row.SourceFAQID,
		Product:         row.Product,
		Module:          row.Module,
		Question:        row.Question,
		QuestionNorm:    row.QuestionNorm,
		AnswerShort:     row.AnswerShort,
		AnswerDetail:    row.AnswerDetail,
		Keywords:        row.Keywords,
		SourceURL:       row.SourceURL,
		SourceArticle:   row.SourceArticle,
		SourceArticleID: row.SourceArticleID,
		SourceUpdatedAt: row.SourceUpdatedAt,
		SourceVersion:   row.SourceVersion,
		QualityFlags:    row.QualityFlags,
		Priority:        row.Priority,
		Status:          row.Status,
		NeedReview:      row.NeedReview,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
		Variants:        vList,
	}
}

type csvImportRow struct {
	item     model.FAQItem
	variants []model.FAQVariant
}

type csvParseResult struct {
	rows   []csvImportRow
	errors []string
}

func parseFAQCSV(rawBytes []byte) (*csvParseResult, error) {
	if len(rawBytes) == 0 {
		return nil, errcode.IllegalParam("请上传 CSV 文件")
	}
	// 剥离 UTF-8 BOM
	rawBytes = bytes.TrimPrefix(rawBytes, []byte{0xEF, 0xBB, 0xBF})

	reader := csv.NewReader(bytes.NewReader(rawBytes))
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true

	var rawRows [][]string
	for {
		rec, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errcode.IllegalParam("CSV 解析失败：" + err.Error())
		}
		rawRows = append(rawRows, rec)
	}
	if len(rawRows) == 0 {
		return nil, errcode.IllegalParam("CSV 不能为空")
	}

	header := make([]string, len(rawRows[0]))
	hasQ, hasAns := false, false
	for i, h := range rawRows[0] {
		col := strings.TrimSpace(h)
		header[i] = col
		if col == "question" {
			hasQ = true
		}
		if col == "answer_short" {
			hasAns = true
		}
	}
	if !hasQ || !hasAns {
		return nil, errcode.IllegalParam("CSV 缺少 question 或 answer_short 列")
	}

	now := time.Now()
	res := &csvParseResult{
		rows:   make([]csvImportRow, 0, max(0, len(rawRows)-1)),
		errors: make([]string, 0),
	}

	for idx := 1; idx < len(rawRows); idx++ {
		values := rawRows[idx]
		allBlank := true
		for _, v := range values {
			if strings.TrimSpace(v) != "" {
				allBlank = false
				break
			}
		}
		if allBlank {
			continue
		}

		mapped := make(map[string]string, len(header))
		for col := 0; col < len(header); col++ {
			val := ""
			if col < len(values) {
				val = values[col]
			}
			mapped[header[col]] = val
		}

		importRow, rowErr := convertCSVImportRow(mapped, now)
		if rowErr != nil {
			if len(res.errors) < maxCSVPreviewErrors {
				res.errors = append(res.errors, fmt.Sprintf("第 %d 行：%s", idx+1, rowErr.Error()))
			}
			continue
		}
		res.rows = append(res.rows, importRow)
	}
	return res, nil
}

func convertCSVImportRow(row map[string]string, now time.Time) (csvImportRow, error) {
	question := strings.TrimSpace(row["question"])
	norm := faqengine.Normalize(question)
	if norm == "" {
		return csvImportRow{}, errors.New("标准问为空")
	}
	answerShort := strings.TrimSpace(row["answer_short"])
	if answerShort == "" {
		return csvImportRow{}, errors.New("短答案为空")
	}

	source := strings.TrimSpace(row["source"])
	if source == "" {
		source = "FEISHU_HC"
	}
	var sourceFAQIDPtr *string
	if sfid := strings.TrimSpace(row["source_faq_id"]); sfid != "" {
		sourceFAQIDPtr = &sfid
	}
	product := strings.TrimSpace(row["product"])

	rawStatus := strings.ToUpper(strings.TrimSpace(row["status"]))
	legacyDraft := rawStatus == "DRAFT"
	var status string
	if legacyDraft {
		status = "DISABLED"
	} else {
		var err error
		status, err = normalizeFAQStatus(rawStatus)
		if err != nil {
			return csvImportRow{}, errors.New("状态只能是 ENABLED 或 DISABLED")
		}
	}

	needReview := legacyDraft || parseCSVBool(row["need_review"])
	if status == "ENABLED" {
		needReview = false
	}

	faqID := strings.TrimSpace(row["faq_id"])
	if faqID == "" {
		sfVal := ""
		if sourceFAQIDPtr != nil {
			sfVal = *sourceFAQIDPtr
		}
		faqID = faqengine.ImportedFAQID(source, sfVal, product, norm)
	}

	priority, _ := strconv.Atoi(strings.TrimSpace(row["priority"]))
	var srcUpdated *time.Time
	if d := strings.TrimSpace(row["source_updated_at"]); d != "" {
		if parsed, err := time.ParseInLocation("2006-01-02", d, time.Local); err == nil {
			srcUpdated = &parsed
		}
	}

	item := model.FAQItem{
		FAQID:           faqID,
		Source:          source,
		SourceFAQID:     sourceFAQIDPtr,
		Product:         product,
		Module:          strings.TrimSpace(row["module"]),
		Question:        question,
		QuestionNorm:    norm,
		AnswerShort:     answerShort,
		AnswerDetail:    strings.TrimSpace(row["answer_detail"]),
		Keywords:        strings.TrimSpace(row["keywords"]),
		SourceURL:       strings.TrimSpace(row["source_url"]),
		SourceArticle:   strings.TrimSpace(row["source_article"]),
		SourceArticleID: strings.TrimSpace(row["source_article_id"]),
		SourceUpdatedAt: srcUpdated,
		SourceVersion:   strings.TrimSpace(row["source_version"]),
		QualityFlags:    strings.TrimSpace(row["quality_flags"]),
		Priority:        priority,
		Status:          status,
		NeedReview:      needReview,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	var rawVars []string
	for _, part := range strings.Split(row["variants"], "|") {
		if t := strings.TrimSpace(part); t != "" {
			rawVars = append(rawVars, t)
		}
	}
	return csvImportRow{
		item:     item,
		variants: buildVariantModels(item.FAQID, item.QuestionNorm, rawVars, now),
	}, nil
}

func buildImportPreviewResponse(parsed *csvParseResult, imported int) *ImportPreviewResponse {
	samples := make([]ItemResponse, 0, min(maxCSVPreviewSamples, len(parsed.rows)))
	for i := 0; i < len(parsed.rows) && i < maxCSVPreviewSamples; i++ {
		samples = append(samples, toItemResponse(parsed.rows[i].item, parsed.rows[i].variants))
	}
	errs := parsed.errors
	if errs == nil {
		errs = []string{}
	}
	return &ImportPreviewResponse{
		Total:    len(parsed.rows) + len(parsed.errors),
		Valid:    len(parsed.rows),
		Invalid:  len(parsed.errors),
		Imported: imported,
		Errors:   errs,
		Samples:  samples,
	}
}

func parseCSVBool(raw string) bool {
	t := strings.TrimSpace(raw)
	return t == "1" || strings.EqualFold(t, "true")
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
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	if len(text) <= 10 {
		if d, err := time.ParseInLocation("2006-01-02", text, time.Local); err == nil {
			end := time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 999_000_000, time.Local)
			return &end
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

func dedupStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; !dup {
			seen[t] = struct{}{}
			out = append(out, t)
		}
	}
	return out
}

func clamp(val, low, high int) int {
	if val < low {
		return low
	}
	if val > high {
		return high
	}
	return val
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
