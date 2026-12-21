package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
)

// ImportJSONL 批量解析 JSONL 文本并按 external_id 幂等写入或更新评测用例。
func (s *Service) ImportJSONL(ctx context.Context, datasetID, casesJSONL, referencesJSONL string) (*ImportResponse, error) {
	if _, err := s.requireDataset(ctx, datasetID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(casesJSONL) == "" {
		return nil, errcode.IllegalParam("导入内容不能为空")
	}

	refs := make(map[string]string)
	n := 0
	for line := range strings.SplitSeq(referencesJSONL, "\n") {
		n++
		line = strings.TrimSpace(stripUTF8BOM(line))
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			return nil, errcode.IllegalParam(fmt.Sprintf("参考答案第 %d 行 JSON 格式不正确", n))
		}
		id, ref := strings.TrimSpace(firstString(obj, "id")), strings.TrimSpace(firstString(obj, "reference"))
		if id != "" && ref != "" {
			refs[id] = ref
		}
	}

	// 解析和校验不占用数据集行锁。保留原行号及重复题号的先后顺序。
	result := &ImportResponse{Errors: []string{}}
	var rows []model.RagEvalCase
	n = 0
	for line := range strings.SplitSeq(casesJSONL, "\n") {
		n++
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line = strings.TrimSpace(stripUTF8BOM(line))
		if line == "" {
			continue
		}
		row, problem := parseImportRow(datasetID, line, refs)
		if problem != "" {
			result.Skipped++
			result.Errors = append(result.Errors, fmt.Sprintf("第 %d 行%s", n, problem))
			continue
		}
		rows = append(rows, row)
	}
	count, err := s.changeCases(ctx, datasetID, func(tx *gorm.DB, id string) error {
		for i := range rows {
			row := &rows[i]
			row.DatasetID = id
			var existing model.RagEvalCase
			if row.ExternalID != "" {
				// 按数据库自身的排序规则匹配外部题号，兼容 MySQL 与 SQLite。
				err := tx.Select("id", "reference_answer").Where("dataset_id = ? AND external_id = ?", id, row.ExternalID).First(&existing).Error
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			}
			if existing.ID == 0 {
				if err := tx.Create(row).Error; err != nil {
					return err
				}
				result.Created++
				continue
			}
			if row.ReferenceAnswer == "" {
				row.ReferenceAnswer = strings.TrimSpace(existing.ReferenceAnswer)
			}
			if err := updateCase(tx, &existing, row); err != nil {
				return err
			}
			result.Updated++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result.TotalCount = count
	return result, nil
}

func parseImportRow(datasetID, line string, refByID map[string]string) (model.RagEvalCase, string) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return model.RagEvalCase{}, " JSON 解析失败"
	}
	question := strings.TrimSpace(firstString(obj, "question"))
	if question == "" {
		return model.RagEvalCase{}, "缺少 question 字段"
	}
	externalID := strings.TrimSpace(firstString(obj, "id", "external_id", "externalId"))
	ref := strings.TrimSpace(firstString(obj, "reference", "reference_answer", "referenceAnswer"))
	if ref == "" && externalID != "" {
		ref = refByID[externalID]
	}
	behavior := strings.ToUpper(strings.TrimSpace(firstString(obj, "expected_behavior", "expectedBehavior")))
	if behavior == "" {
		behavior = "ANSWER"
	}
	expChannel := strings.ToUpper(strings.TrimSpace(firstString(obj, "expected_channel", "expectedChannel")))
	if expChannel == "" {
		if behavior == "ANSWER" {
			expChannel = "ANY"
		} else {
			expChannel = "REJECT"
		}
	}

	var evidence []string
	arr, _ := obj["evidence"].([]any)
	for _, item := range arr {
		if v, ok := item.(string); ok && strings.TrimSpace(v) != "" {
			evidence = append(evidence, strings.TrimSpace(v))
		}
	}
	enabledVal, ok := obj["enabled"].(bool)
	if !ok {
		enabledVal = true
	}
	draftReq := CaseSaveRequest{
		ExternalID:       externalID,
		Question:         question,
		PreviousQuestion: firstString(obj, "previous_question", "previousQuestion"),
		ExpectedChannel:  expChannel,
		ExpectedBehavior: behavior,
		ExpectedFAQID:    firstString(obj, "expected_faq_id", "expectedFaqId"),
		GoldenDocID:      firstString(obj, "doc_id", "golden_doc_id", "goldenDocId"),
		Evidence:         evidence,
		ReferenceAnswer:  ref,
		AnswerCheck:      firstString(obj, "answer_check", "answerCheck"),
		Enabled:          &enabledVal,
	}

	row, err := normalizeCaseDraft(datasetID, draftReq, nil)
	if err != nil {
		return row, "：" + err.Error()
	}
	return row, ""
}

func stripUTF8BOM(s string) string {
	return strings.TrimPrefix(s, "\uFEFF")
}
