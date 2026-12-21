package eval

import (
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
)

// CompareRunResults 对比相同裁判指纹的两个已完成批次，输出公共样本涨跌明细。
func CompareRunResults(beforeRun *model.RagEvalRun, beforeRows []model.RagEvalResult, afterRun *model.RagEvalRun, afterRows []model.RagEvalResult) (*CompareResponse, error) {
	if !IsCompletedStatus(beforeRun.Status) || !IsCompletedStatus(afterRun.Status) {
		return nil, errcode.IllegalParam("仅支持对比已完成（成功或部分失败）的评测批次")
	}
	beforeFP := extractJudgeFingerprint(beforeRun.JudgeConfigJSON)
	afterFP := extractJudgeFingerprint(afterRun.JudgeConfigJSON)
	if beforeFP == "" || afterFP == "" || beforeFP != afterFP {
		return nil, errcode.IllegalParam("两个批次使用的裁判模型、参数或 RAGAS 版本不同，不能直接对比")
	}

	left := make(map[string]*model.RagEvalResult, len(beforeRows))
	for i := range beforeRows {
		left[resultMatchKey(&beforeRows[i])] = &beforeRows[i]
	}

	changes := make([]map[string]any, 0)
	matchedBefore := make(map[string][]float64)
	matchedAfter := make(map[string][]float64)
	improved := 0
	regressed := 0
	unchanged := 0

	for i := range afterRows {
		newRow := &afterRows[i]
		key := resultMatchKey(newRow)
		oldRow, found := left[key]
		if !found {
			continue
		}
		delta := make(map[string]float64)
		sumDelta := 0.0
		cntDelta := 0
		for _, metric := range AllMetrics {
			oldVal := scoreOf(oldRow, metric)
			newVal := scoreOf(newRow, metric)
			if oldVal != nil && newVal != nil {
				diff := round4(*newVal - *oldVal)
				delta[metric] = diff
				sumDelta += diff
				cntDelta++
				matchedBefore[metric] = append(matchedBefore[metric], *oldVal)
				matchedAfter[metric] = append(matchedAfter[metric], *newVal)
			}
		}
		if cntDelta > 0 {
			switch {
			case sumDelta > 0.005:
				improved++
			case sumDelta < -0.005:
				regressed++
			default:
				unchanged++
			}
		}
		changes = append(changes, map[string]any{
			"key":            key,
			"externalId":     newRow.ExternalID,
			"userInput":      newRow.UserInput,
			"beforeChannel":  oldRow.ActualChannel,
			"afterChannel":   newRow.ActualChannel,
			"beforeResultId": oldRow.ResultID,
			"afterResultId":  newRow.ResultID,
			"beforeScores":   allScoresMap(oldRow),
			"afterScores":    allScoresMap(newRow),
			"delta":          delta,
			"reviewStatus":   newRow.ReviewStatus,
		})
	}
	if len(changes) == 0 {
		return nil, errcode.IllegalParam("两个批次没有可对齐的共同样本，无法直接对比")
	}

	metricDelta := make(map[string]float64)
	for _, metric := range AllMetrics {
		bVals := matchedBefore[metric]
		aVals := matchedAfter[metric]
		if len(bVals) > 0 && len(aVals) > 0 {
			metricDelta[metric] = round4(meanFloat64(aVals) - meanFloat64(bVals))
		}
	}

	return &CompareResponse{
		BeforeRunID:    beforeRun.RunID,
		BeforeRunName:  beforeRun.Name,
		AfterRunID:     afterRun.RunID,
		AfterRunName:   afterRun.Name,
		MatchedCases:   len(changes),
		ImprovedCases:  improved,
		RegressedCases: regressed,
		UnchangedCases: unchanged,
		BeforeSummary:  parseJSONObject(beforeRun.SummaryJSON),
		AfterSummary:   parseJSONObject(afterRun.SummaryJSON),
		MetricDelta:    metricDelta,
		Changes:        changes,
	}, nil
}

func allScoresMap(row *model.RagEvalResult) map[string]any {
	out := make(map[string]any, len(AllMetrics))
	for _, m := range AllMetrics {
		if v := scoreOf(row, m); v != nil {
			out[m] = *v
		} else {
			out[m] = nil
		}
	}
	return out
}

func resultMatchKey(row *model.RagEvalResult) string {
	if strings.TrimSpace(row.ExternalID) != "" {
		return strings.TrimSpace(row.ExternalID)
	}
	if row.CaseID != nil && strings.TrimSpace(*row.CaseID) != "" {
		return strings.TrimSpace(*row.CaseID)
	}
	if row.TraceID != nil && strings.TrimSpace(*row.TraceID) != "" {
		return strings.TrimSpace(*row.TraceID)
	}
	return row.ResultID
}

func extractJudgeFingerprint(raw string) string {
	m := parseJSONObject(raw)
	for _, k := range []string{"fingerprint", "judgeFingerprint", "judge_fingerprint"} {
		if v, ok := m[k]; ok && v != nil {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func meanFloat64(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	return sum / float64(len(vals))
}
