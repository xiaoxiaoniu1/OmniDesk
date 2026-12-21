package eval

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

func scoreSamples(rows []model.RagEvalResult) []*aiv1.EvalSampleInput {
	samples := make([]*aiv1.EvalSampleInput, 0, len(rows))
	for i := range rows {
		r := &rows[i]

		if r.ReviewStatus == "GENERATION_FAILURE" || r.ExpectedBehavior != "ANSWER" || (r.AnswerStatus != "GENERATED" && r.AnswerStatus != "FAQ") {
			continue
		}
		snippets := parseContextSnippets(r.RetrievedContextsJSON, nil)
		ctxTexts := make([]string, 0, len(snippets))
		for _, sn := range snippets {
			if strings.TrimSpace(sn.Text) != "" {
				ctxTexts = append(ctxTexts, sn.Text)
			}
		}
		samples = append(samples, &aiv1.EvalSampleInput{
			Id:                r.ResultID,
			UserInput:         r.UserInput,
			Response:          r.AnswerText,
			RetrievedContexts: ctxTexts,
			Reference:         r.ReferenceAnswer,
			ExpectedBehavior:  r.ExpectedBehavior,
			Status:            r.AnswerStatus,
			ActualChannel:     r.ActualChannel,
		})
	}

	return samples
}

// 批量 RPC 失败时按单题降级。取消、丢锁或服务关闭都必须停止后续请求。
func (s *Service) judge(ctx context.Context, samples []*aiv1.EvalSampleInput, metrics []string, config *string) []*aiv1.EvalSampleScore {
	if len(samples) == 0 || ctx.Err() != nil {
		return nil
	}
	if s.aiEngine == nil {
		return judgeFailures(samples, "JudgeUnavailable")
	}
	// Python 按样本并发，单个样本内逐项评测。每项有独立的超时预算。
	timeout := time.Duration(s.cfg.ScoreTimeoutSecs) * time.Second * time.Duration(len(metrics))
	call, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	resp, err := s.aiEngine.ScoreRagBatch(call, &aiv1.ScoreRagBatchRequest{
		Samples:        samples,
		Metrics:        metrics,
		TimeoutSeconds: float64(s.cfg.ScoreTimeoutSecs),
		Concurrency:    int32(s.cfg.ScoreConcurrency),
	})

	cancel()
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		if len(samples) == 1 {
			return judgeFailures(samples, "ScoreRPCError")
		}
		results := make([]*aiv1.EvalSampleScore, 0, len(samples))
		for i := range samples {
			if ctx.Err() != nil {
				return nil
			}
			results = append(results, s.judge(ctx, samples[i:i+1], metrics, config)...)
		}
		return results
	}
	*config = mergeJudgeConfig(*config, resp.GetJudgeConfigJson(), resp.GetJudgeFingerprint())
	byID := make(map[string]*aiv1.EvalSampleScore, len(resp.GetResults()))
	for _, item := range resp.GetResults() {
		if item != nil && strings.TrimSpace(item.GetId()) != "" {
			byID[strings.TrimSpace(item.GetId())] = item
		}
	}

	ordered := make([]*aiv1.EvalSampleScore, len(samples))
	results := resp.GetResults()
	for i, sample := range samples {
		score := byID[sample.Id]
		if score == nil && len(results) == len(samples) && strings.TrimSpace(results[i].GetId()) == "" {
			score = results[i]
		}
		if score == nil {
			score = judgeFailure(sample.Id, "EmptyJudgeResult")
		}
		ordered[i] = score
	}
	return ordered
}

func judgeFailure(id, code string) *aiv1.EvalSampleScore {
	return &aiv1.EvalSampleScore{Id: id, Errors: map[string]string{"judge": code}}
}

func judgeFailures(samples []*aiv1.EvalSampleInput, code string) []*aiv1.EvalSampleScore {
	results := make([]*aiv1.EvalSampleScore, len(samples))
	for i, sample := range samples {
		results[i] = judgeFailure(sample.Id, code)
	}
	return results
}

func saveScore(tx *gorm.DB, id string, sc *aiv1.EvalSampleScore) error {
	scores := sc.GetScores()
	updates := map[string]any{
		"faithfulness":        scoreMapPtr(scores, MetricFaithfulness),
		"response_relevancy":  scoreMapPtr(scores, MetricResponseRelevancy),
		"context_precision":   scoreMapPtr(scores, MetricContextPrecision),
		"context_recall":      scoreMapPtr(scores, MetricContextRecall),
		"factual_correctness": scoreMapPtr(scores, MetricFactualCorrectness),
		"metric_details_json": nonEmptyStr(sc.GetMetricDetailsJson(), "{}"),
	}

	updates["errors_json"] = "{}"
	if len(sc.GetErrors()) > 0 {
		b, _ := json.Marshal(sc.GetErrors())
		updates["errors_json"] = string(b)
	}
	// 人工复核可能与打分同时发生，只能修改仍处于初始状态的样本。
	rev := strings.ToUpper(strings.TrimSpace(sc.GetReview()))
	if _, valid := validReviewStatuses[rev]; valid {
		updates["review_status"] = gorm.Expr("CASE WHEN review_status = ? AND review_note = ? THEN ? ELSE review_status END", "PENDING", "", rev)
	}
	return tx.Model(&model.RagEvalResult{}).Where("result_id = ?", id).Updates(updates).Error
}

func scoreMapPtr(m map[string]float64, key string) *float64 {
	if m == nil {
		return nil
	}
	if v, ok := m[key]; ok {
		val := v
		return &val
	}
	return nil
}

func mergeJudgeConfig(currentJSON, incomingJSON, fingerprint string) string {
	m := parseJSONObject(incomingJSON)
	if len(m) == 0 {
		m = parseJSONObject(currentJSON)
	}
	if strings.TrimSpace(fingerprint) != "" {
		m["fingerprint"] = strings.TrimSpace(fingerprint)
	}
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func (s *Service) fallbackJudgeConfigJSON(ctx context.Context, current string) string {
	if s.aiEngine == nil {
		return current
	}
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	h, err := s.aiEngine.Health(call)
	if err != nil || h == nil || strings.TrimSpace(h.GetJudgeFingerprint()) == "" {
		return current
	}
	return mergeJudgeConfig(current, "{}", h.GetJudgeFingerprint())
}
