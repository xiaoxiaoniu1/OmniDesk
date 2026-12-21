package faq

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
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
	maxCSVPreviewErrors  = 50
	maxCSVPreviewSamples = 10
)

// AdminImportPreview 解析并校验 CSV 内容，仅返回预览统计与最多 10 条样例，不写数据库。
func (s *Service) AdminImportPreview(ctx context.Context, csvBytes []byte) (*ImportPreviewResponse, error) {
	parsed, err := parseFAQCSV(ctx, csvBytes, true)
	if err != nil {
		return nil, err
	}
	return buildImportPreviewResponse(parsed, 0), nil
}

// AdminImportCSV 批量导入 CSV 中的 FAQ 词条与同义问，并递增索引版本。
func (s *Service) AdminImportCSV(ctx context.Context, csvBytes []byte, operatorID string) (*ImportPreviewResponse, error) {
	parsed, err := parseFAQCSV(ctx, csvBytes, false)
	if err != nil {
		return nil, err
	}
	if len(parsed.errors) > 0 {
		limit := min(5, len(parsed.errors))
		return nil, errcode.IllegalParam(strings.Join(parsed.errors[:limit], "；"))
	}

	err = s.changeIndex(ctx, func(tx *gorm.DB) error {
		const batchSize = 100
		for batch := range slices.Chunk(parsed.rows, batchSize) {
			if err := importRows(tx, batch); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return buildImportPreviewResponse(parsed, parsed.valid), nil
}

// 同一批中的重复编号沿用最后一次导入的同义问，整份文件只提交一次版本变更。
func importRows(tx *gorm.DB, rows []csvImportRow) error {
	items := make([]model.FAQItem, len(rows))
	ids := make([]string, 0, len(rows))
	last := make(map[string]int, len(rows))
	for i, r := range rows {
		items[i] = r.item
		id := r.item.FAQID
		if _, seen := last[id]; !seen {
			ids = append(ids, id)
		}
		last[id] = i
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "faq_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"source", "source_faq_id", "product", "module", "question", "question_norm", "answer_short", "answer_detail",
			"keywords", "source_url", "source_article", "source_article_id", "source_updated_at", "source_version",
			"quality_flags", "priority", "status", "need_review", "updated_at",
		}),
	}).Create(&items).Error; err != nil {
		return err
	}
	// MySQL 的 ON DUPLICATE KEY 也可能命中来源或问题唯一键，避免给不存在的编号写同义问。
	if tx.Dialector.Name() == "mysql" {
		var count int64
		if err := tx.Model(&model.FAQItem{}).Where("faq_id IN ?", ids).Count(&count).Error; err != nil {
			return err
		}
		if count != int64(len(ids)) {
			return errcode.IllegalParam("导入的 FAQ 编号与已有来源或问题冲突")
		}
	}
	if err := tx.Where("faq_id IN ?", ids).Delete(&model.FAQVariant{}).Error; err != nil {
		return err
	}
	var variants []model.FAQVariant
	for _, id := range ids {
		variants = append(variants, rows[last[id]].variants...)
	}
	if len(variants) > 0 {
		return tx.CreateInBatches(&variants, 100).Error
	}
	return nil
}

type csvImportRow struct {
	item     model.FAQItem
	variants []model.FAQVariant
}

type csvParseResult struct {
	rows           []csvImportRow
	valid, invalid int
	errors         []string
}

func parseFAQCSV(ctx context.Context, raw []byte, preview bool) (*csvParseResult, error) {
	if len(raw) == 0 {
		return nil, errcode.IllegalParam("请上传 CSV 文件")
	}
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})))
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	header, err := reader.Read()
	if errors.Is(err, io.EOF) {
		return nil, errcode.IllegalParam("CSV 不能为空")
	}
	if err != nil {
		return nil, errcode.IllegalParam("CSV 解析失败：" + err.Error())
	}
	for i, h := range header {
		header[i] = strings.TrimSpace(h)
	}
	if !slices.Contains(header, "question") || !slices.Contains(header, "answer_short") {
		return nil, errcode.IllegalParam("CSV 缺少 question 或 answer_short 列")
	}
	res := &csvParseResult{errors: []string{}}
	mapped := make(map[string]string, len(header))
	now := time.Now()
	for line := 2; ; line++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		values, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errcode.IllegalParam("CSV 解析失败：" + err.Error())
		}
		if !slices.ContainsFunc(values, func(v string) bool { return strings.TrimSpace(v) != "" }) {
			continue
		}
		for i, h := range header {
			mapped[h] = ""
			if i < len(values) {
				mapped[h] = values[i]
			}
		}
		row, err := convertCSVImportRow(mapped, now)
		if err != nil {
			res.invalid++
			if len(res.errors) < maxCSVPreviewErrors {
				res.errors = append(res.errors, fmt.Sprintf("第 %d 行：%s", line, err))
			}
			continue
		}
		res.valid++
		if !preview || len(res.rows) < maxCSVPreviewSamples {
			res.rows = append(res.rows, row)
		}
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
	sourceFAQID := strings.TrimSpace(row["source_faq_id"])
	var sourceFAQIDPtr *string
	if sourceFAQID != "" {
		sourceFAQIDPtr = &sourceFAQID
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
		faqID = faqengine.ImportedFAQID(source, sourceFAQID, product, norm)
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

	return csvImportRow{
		item:     item,
		variants: buildVariantModels(item.FAQID, item.QuestionNorm, strings.Split(row["variants"], "|"), now),
	}, nil
}

func buildImportPreviewResponse(parsed *csvParseResult, imported int) *ImportPreviewResponse {
	rows := parsed.rows[:min(maxCSVPreviewSamples, len(parsed.rows))]
	samples := make([]ItemResponse, len(rows))
	for i, row := range rows {
		samples[i] = toItemResponse(row.item, row.variants)
	}
	return &ImportPreviewResponse{
		Total: parsed.valid + parsed.invalid, Valid: parsed.valid, Invalid: parsed.invalid,
		Imported: imported, Errors: parsed.errors, Samples: samples,
	}
}

func parseCSVBool(raw string) bool {
	t := strings.TrimSpace(raw)
	return t == "1" || strings.EqualFold(t, "true")
}
