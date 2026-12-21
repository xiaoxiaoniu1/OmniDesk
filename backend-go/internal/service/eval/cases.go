package eval

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"gorm.io/gorm"
)

// ListCases 分页查询指定数据集下的评测用例。
func (s *Service) ListCases(ctx context.Context, datasetID, keyword, expectedChannel, expectedBehavior string, enabled *bool, page, size int) (*PageResponse[CaseResponse], error) {
	if _, err := s.requireDataset(ctx, datasetID); err != nil {
		return nil, err
	}
	q := s.db.WithContext(ctx).Model(&model.RagEvalCase{}).Where("dataset_id = ?", strings.TrimSpace(datasetID))
	if ch := strings.TrimSpace(expectedChannel); ch != "" {
		q = q.Where("expected_channel = ?", strings.ToUpper(ch))
	}
	if bh := strings.TrimSpace(expectedBehavior); bh != "" {
		q = q.Where("expected_behavior = ?", strings.ToUpper(bh))
	}
	if enabled != nil {
		q = q.Where("enabled = ?", *enabled)
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(question LIKE ? OR external_id LIKE ? OR golden_doc_id LIKE ?)", like, like, like)
	}

	return readPage(q, page, size, 100, "id ASC", toCaseResponse)
}

// 所有增删及导入在同一个数据集行锁下刷新计数，避免并发覆盖 case_count。
func (s *Service) changeCases(ctx context.Context, datasetID string, change func(*gorm.DB, string) error) (int, error) {
	var count int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockDataset(tx, datasetID)
		if err != nil {
			return err
		}
		if err := change(tx, ds.DatasetID); err != nil {
			return err
		}
		if err := tx.Model(&model.RagEvalCase{}).Where("dataset_id = ?", ds.DatasetID).Count(&count).Error; err != nil {
			return err
		}
		return tx.Model(ds).Updates(map[string]any{"case_count": count, "updated_at": time.Now()}).Error
	})
	return int(count), err
}

func findCase(db *gorm.DB, id string) (*model.RagEvalCase, error) {
	var row model.RagEvalCase
	err := db.Where("case_id = ?", strings.TrimSpace(id)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errcode.IllegalParam("评测用例不存在")
	}
	return &row, err
}

func updateCase(tx *gorm.DB, existing *model.RagEvalCase, updated *model.RagEvalCase) error {
	// Select 写入空字符串及 enabled=false，禁止覆盖用例标识与创建时间。
	return tx.Model(existing).Select("external_id", "question", "previous_question", "expected_channel", "expected_behavior",
		"expected_faq_id", "golden_doc_id", "evidence_json", "reference_answer", "answer_check", "enabled", "updated_at").
		Updates(updated).Error
}

// CreateCase 在指定数据集中新增单条评测用例。
func (s *Service) CreateCase(ctx context.Context, datasetID string, req CaseSaveRequest) (*CaseResponse, error) {
	var row model.RagEvalCase
	_, err := s.changeCases(ctx, datasetID, func(tx *gorm.DB, id string) error {
		var err error
		row, err = normalizeCaseDraft(id, req, nil)
		if err != nil {
			return err
		}
		return tx.Create(&row).Error
	})
	if err != nil {
		return nil, err
	}
	dto := toCaseResponse(&row)
	return &dto, nil
}

// UpdateCase 更新指定评测用例。
func (s *Service) UpdateCase(ctx context.Context, caseID string, req CaseSaveRequest) (*CaseResponse, error) {
	existing, err := findCase(s.db.WithContext(ctx), caseID)
	if err != nil {
		return nil, err
	}
	var updated model.RagEvalCase
	_, err = s.changeCases(ctx, existing.DatasetID, func(tx *gorm.DB, id string) error {
		current, err := findCase(tx, caseID)
		if err != nil {
			return err
		}
		updated, err = normalizeCaseDraft(id, req, current)
		if err != nil {
			return err
		}
		return updateCase(tx, current, &updated)
	})
	if err != nil {
		return nil, err
	}
	dto := toCaseResponse(&updated)
	return &dto, nil
}

// DeleteCase 删除单条评测用例并刷新数据集计数。
func (s *Service) DeleteCase(ctx context.Context, caseID string) error {
	row, err := findCase(s.db.WithContext(ctx), caseID)
	if err != nil {
		return err
	}
	_, err = s.changeCases(ctx, row.DatasetID, func(tx *gorm.DB, _ string) error {
		return tx.Delete(row).Error
	})
	return err
}

func normalizeCaseDraft(datasetID string, req CaseSaveRequest, existing *model.RagEvalCase) (model.RagEvalCase, error) {
	question := strings.TrimSpace(req.Question)
	if question == "" || utf8.RuneCountInString(question) > 2000 {
		return model.RagEvalCase{}, errcode.IllegalParam("问题正文不能为空且不超过 2000 字")
	}
	expChannel := strings.ToUpper(strings.TrimSpace(req.ExpectedChannel))
	if expChannel == "" {
		expChannel = "ANY"
	}
	if _, ok := validExpectedChannels[expChannel]; !ok {
		return model.RagEvalCase{}, errcode.IllegalParam("预期通道只能为 ANY、FAQ、RAG 或 REJECT")
	}
	expBehavior := strings.ToUpper(strings.TrimSpace(req.ExpectedBehavior))
	if expBehavior == "" {
		expBehavior = "ANSWER"
	}
	if _, ok := validExpectedBehaviors[expBehavior]; !ok {
		return model.RagEvalCase{}, errcode.IllegalParam("预期行为只能为 ANSWER、NO_ANSWER 或 OUT_OF_SCOPE")
	}
	extID := strings.TrimSpace(req.ExternalID)
	if utf8.RuneCountInString(extID) > 64 {
		return model.RagEvalCase{}, errcode.IllegalParam("外部题号不超过 64 字")
	}
	prevQ := strings.TrimSpace(req.PreviousQuestion)
	if utf8.RuneCountInString(prevQ) > 1000 {
		return model.RagEvalCase{}, errcode.IllegalParam("上文追问不超过 1000 字")
	}
	ansCheck := strings.TrimSpace(req.AnswerCheck)
	if utf8.RuneCountInString(ansCheck) > 512 {
		return model.RagEvalCase{}, errcode.IllegalParam("检查要点不超过 512 字")
	}

	evBytes, _ := json.Marshal(nonNilSlice(req.Evidence))
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	now := time.Now()
	caseID := ids.NewID()
	createdAt := now
	if existing != nil {
		caseID = existing.CaseID
		createdAt = existing.CreatedAt
	}

	return model.RagEvalCase{
		CaseID:           caseID,
		DatasetID:        datasetID,
		ExternalID:       extID,
		Question:         question,
		PreviousQuestion: prevQ,
		ExpectedChannel:  expChannel,
		ExpectedBehavior: expBehavior,
		ExpectedFAQID:    strings.TrimSpace(req.ExpectedFAQID),
		GoldenDocID:      strings.TrimSpace(req.GoldenDocID),
		EvidenceJSON:     string(evBytes),
		ReferenceAnswer:  strings.TrimSpace(req.ReferenceAnswer),
		AnswerCheck:      ansCheck,
		Enabled:          enabled,
		CreatedAt:        createdAt,
		UpdatedAt:        now,
	}, nil
}

func toCaseResponse(c *model.RagEvalCase) CaseResponse {
	return CaseResponse{
		CaseID:           c.CaseID,
		DatasetID:        c.DatasetID,
		ExternalID:       c.ExternalID,
		Question:         c.Question,
		PreviousQuestion: c.PreviousQuestion,
		ExpectedChannel:  c.ExpectedChannel,
		ExpectedBehavior: c.ExpectedBehavior,
		ExpectedFAQID:    c.ExpectedFAQID,
		GoldenDocID:      c.GoldenDocID,
		Evidence:         parseStringSlice(c.EvidenceJSON),
		ReferenceAnswer:  c.ReferenceAnswer,
		AnswerCheck:      c.AnswerCheck,
		Enabled:          c.Enabled,
		CreatedAt:        c.CreatedAt,
		UpdatedAt:        c.UpdatedAt,
	}
}
