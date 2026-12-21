package eval

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
)

// ListResults 分页筛选某批评测的逐题明细。
func (s *Service) ListResults(ctx context.Context, runID, actualChannel, reviewStatus, expectedBehavior string, lowScoreOnly *bool, keyword string, page, size int) (*PageResponse[ResultResponse], error) {
	if _, err := s.requireRun(ctx, runID); err != nil {
		return nil, err
	}
	q := s.db.WithContext(ctx).Model(&model.RagEvalResult{}).Where("run_id = ?", strings.TrimSpace(runID))
	if ch := strings.TrimSpace(actualChannel); ch != "" {
		q = q.Where("actual_channel = ?", ch)
	}
	if rv := strings.TrimSpace(reviewStatus); rv != "" {
		q = q.Where("review_status = ?", rv)
	}
	if bh := strings.TrimSpace(expectedBehavior); bh != "" {
		q = q.Where("expected_behavior = ?", bh)
	}
	if lowScoreOnly != nil && *lowScoreOnly {
		q = q.Where(
			"((faithfulness IS NOT NULL AND faithfulness < 0.6) OR "+
				"(response_relevancy IS NOT NULL AND response_relevancy < 0.6) OR "+
				"(context_precision IS NOT NULL AND context_precision < 0.6) OR "+
				"(context_recall IS NOT NULL AND context_recall < 0.6) OR "+
				"(factual_correctness IS NOT NULL AND factual_correctness < 0.6) OR "+
				"source_evidence_passed = ? OR routing_matched = ? OR review_status = ?)",
			false, false, "GENERATION_FAILURE",
		)
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(user_input LIKE ? OR external_id LIKE ?)", like, like)
	}

	return readPage(q, page, size, 100, "id ASC", toResultResponse)
}

// GetResult 查询单条评测明细。
func (s *Service) GetResult(ctx context.Context, resultID string) (*ResultResponse, error) {
	row, err := s.requireResult(ctx, resultID)
	if err != nil {
		return nil, err
	}
	dto := toResultResponse(row)
	return &dto, nil
}

// ReviewResult 更新单题人工复核状态与备注。
func (s *Service) ReviewResult(ctx context.Context, resultID, reviewStatus, reviewNote string) (*ResultResponse, error) {
	row, err := s.requireResult(ctx, resultID)
	if err != nil {
		return nil, err
	}
	st := strings.ToUpper(strings.TrimSpace(reviewStatus))
	if _, ok := validReviewStatuses[st]; !ok {
		return nil, errcode.IllegalParam("无效的复核状态")
	}
	note := strings.TrimSpace(reviewNote)
	if utf8.RuneCountInString(note) > 512 {
		return nil, errcode.IllegalParam("复核备注不能超过 512 字")
	}
	if err := s.db.WithContext(ctx).Model(&model.RagEvalResult{}).
		Where("result_id = ?", row.ResultID).
		Updates(map[string]any{
			"review_status": st,
			"review_note":   note,
		}).Error; err != nil {
		return nil, err
	}
	row.ReviewStatus = st
	row.ReviewNote = note
	dto := toResultResponse(row)
	return &dto, nil
}

func (s *Service) requireResult(ctx context.Context, resultID string) (*model.RagEvalResult, error) {
	id := strings.TrimSpace(resultID)
	if id == "" {
		return nil, errcode.IllegalParam("结果编号不能为空")
	}
	var row model.RagEvalResult
	if err := s.db.WithContext(ctx).Where("result_id = ?", id).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("评测明细不存在")
		}
		return nil, err
	}
	return &row, nil
}

func toResultResponse(r *model.RagEvalResult) ResultResponse {
	return ResultResponse{
		ResultID:             r.ResultID,
		RunID:                r.RunID,
		CaseID:               r.CaseID,
		ExternalID:           r.ExternalID,
		TraceID:              r.TraceID,
		UserInput:            r.UserInput,
		PreviousQuestion:     r.PreviousQuestion,
		RewrittenQueries:     parseStringSlice(r.RewrittenQueriesJSON),
		Intent:               r.Intent,
		RetrievalStrategy:    r.RetrievalStrategy,
		AgentTrace:           parseJSONObjectList(r.AgentTraceJSON),
		ExpectedChannel:      r.ExpectedChannel,
		ActualChannel:        r.ActualChannel,
		RoutingMatched:       r.RoutingMatched,
		ExpectedBehavior:     r.ExpectedBehavior,
		MatchedFAQID:         r.MatchedFAQID,
		FAQBridged:           r.FAQBridged,
		AnswerStatus:         r.AnswerStatus,
		AnswerText:           r.AnswerText,
		ReferenceAnswer:      r.ReferenceAnswer,
		RetrievedContexts:    parseContextSnippets(r.RetrievedContextsJSON, nil),
		UsedSourceIDs:        parseStringSlice(r.UsedSourceIDsJSON),
		RerankStatus:         r.RerankStatus,
		ElapsedMs:            r.ElapsedMs,
		RerankMs:             r.RerankMs,
		SourceEvidencePassed: r.SourceEvidencePassed,
		MissingEvidence:      parseStringSlice(r.MissingEvidenceJSON),
		Faithfulness:         r.Faithfulness,
		ResponseRelevancy:    r.ResponseRelevancy,
		ContextPrecision:     r.ContextPrecision,
		ContextRecall:        r.ContextRecall,
		FactualCorrectness:   r.FactualCorrectness,
		MetricDetails:        parseJSONObject(r.MetricDetailsJSON),
		Errors:               parseJSONObject(r.ErrorsJSON),
		ReviewStatus:         r.ReviewStatus,
		ReviewNote:           r.ReviewNote,
		CreatedAt:            r.CreatedAt,
	}
}
