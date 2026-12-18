package eval

import (
	"encoding/json"
	"math"
	"sort"
	"strings"
	"unicode"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
)

// MatchesExpectedChannel 判断实际通道是否命中预期通道；ANY 返回 nil。
func MatchesExpectedChannel(expected, actual string) *bool {
	exp := strings.ToUpper(strings.TrimSpace(expected))
	if exp == "" || exp == "ANY" {
		return nil
	}
	var matched bool
	switch exp {
	case "FAQ":
		matched = actual == ChannelFAQDirect
	case "RAG":
		matched = actual == ChannelRAGDoc || actual == ChannelRAGFAQBridge
	case "REJECT":
		matched = actual == ChannelNoEvidence
	default:
		matched = false
	}
	return &matched
}

// CheckMissingEvidence 校验黄金文档与关键证据短语是否出现在召回上下文片段中。
func CheckMissingEvidence(goldenDocID string, evidenceList []string, contexts []ContextSnippet) []string {
	if len(evidenceList) == 0 {
		return []string{}
	}
	expectedPrefix := ""
	if trimmed := strings.TrimSpace(goldenDocID); trimmed != "" {
		expectedPrefix = "doc:" + trimmed + "#"
	}

	var corpus strings.Builder
	for _, snippet := range contexts {
		docID := strings.TrimSpace(snippet.DocID)
		if expectedPrefix == "" || strings.HasPrefix(docID, expectedPrefix) || docID == strings.TrimSpace(goldenDocID) {
			corpus.WriteString(snippet.Text)
		}
	}
	normalizedCorpus := stripAllWhitespace(corpus.String())
	missing := make([]string, 0)
	for _, fact := range evidenceList {
		trimmed := strings.TrimSpace(fact)
		if trimmed == "" {
			continue
		}
		if !strings.Contains(normalizedCorpus, stripAllWhitespace(trimmed)) {
			missing = append(missing, fact)
		}
	}
	return missing
}

// SummarizeResults 计算整批评测结果的聚合指标、通道分布、分流准确率、证据通过率与延迟分位。
func SummarizeResults(rows []model.RagEvalResult) map[string]any {
	summary := make(map[string]any)
	summary["total"] = len(rows)

	metrics := make(map[string]any, len(AllMetrics))
	for _, metric := range AllMetrics {
		var vals []float64
		errCount := 0
		for i := range rows {
			if sc := scoreOf(&rows[i], metric); sc != nil {
				vals = append(vals, *sc)
			}
			errMap := parseJSONObject(rows[i].ErrorsJSON)
			if _, hasErr := errMap[metric]; hasErr {
				errCount++
			}
		}
		var meanVal any
		if len(vals) > 0 {
			meanVal = round4(meanFloat64(vals))
		}
		metrics[metric] = map[string]any{
			"mean":   meanVal,
			"scored": len(vals),
			"errors": errCount,
		}
	}
	summary["metrics"] = metrics

	channels := make(map[string]int)
	rerankStatuses := make(map[string]int)
	routingChecked := 0
	routingMatched := 0
	faqDirect := 0
	faqBridged := 0
	evidenceChecked := 0
	evidencePassed := 0
	manualReview := 0
	generationFailures := 0
	withoutReference := 0
	rerankApplicable := 0
	rerankOK := 0
	elapsedList := make([]int64, 0, len(rows))

	for i := range rows {
		row := &rows[i]
		ch := row.ActualChannel
		if ch == "" {
			ch = "UNKNOWN"
		}
		channels[ch]++
		if ch == ChannelFAQDirect {
			faqDirect++
		}
		if row.FAQBridged {
			faqBridged++
		}
		if row.RoutingMatched != nil {
			routingChecked++
			if *row.RoutingMatched {
				routingMatched++
			}
		}
		if row.SourceEvidencePassed != nil {
			evidenceChecked++
			if *row.SourceEvidencePassed {
				evidencePassed++
			}
		}
		if row.ReviewStatus == "MANUAL" {
			manualReview++
		}
		if row.ReviewStatus == "GENERATION_FAILURE" {
			generationFailures++
		}
		if strings.TrimSpace(row.ReferenceAnswer) == "" {
			withoutReference++
		}

		rerank := row.RerankStatus
		if rerank == "" {
			rerank = "NOT_APPLICABLE"
		}
		rerankStatuses[rerank]++
		switch rerank {
		case "RERANKED", "TIMEOUT", "UNAVAILABLE", "INVALID_RESPONSE", "BUSY":
			rerankApplicable++
			if rerank == "RERANKED" {
				rerankOK++
			}
		}
		if row.ElapsedMs >= 0 {
			elapsedList = append(elapsedList, row.ElapsedMs)
		}
	}

	sort.Slice(elapsedList, func(i, j int) bool { return elapsedList[i] < elapsedList[j] })
	latency := map[string]any{
		"p50": percentileInt64(elapsedList, 0.50),
		"p95": percentileInt64(elapsedList, 0.95),
	}

	var routingAcc any
	if routingChecked > 0 {
		routingAcc = round4(float64(routingMatched) / float64(routingChecked))
	}
	faqDirectRate := 0.0
	faqBridgedRate := 0.0
	if len(rows) > 0 {
		faqDirectRate = round4(float64(faqDirect) / float64(len(rows)))
		faqBridgedRate = round4(float64(faqBridged) / float64(len(rows)))
	}
	routing := map[string]any{
		"checked":         routingChecked,
		"matched":         routingMatched,
		"accuracy":        routingAcc,
		"faqDirectCount":  faqDirect,
		"faqDirectRate":   faqDirectRate,
		"faqBridgedCount": faqBridged,
		"faqBridgedRate":  faqBridgedRate,
	}

	var evidenceRate any
	if evidenceChecked > 0 {
		evidenceRate = round4(float64(evidencePassed) / float64(evidenceChecked))
	}
	evidence := map[string]any{
		"checked":  evidenceChecked,
		"passed":   evidencePassed,
		"passRate": evidenceRate,
	}

	var rerankRate any
	if rerankApplicable > 0 {
		rerankRate = round4(float64(rerankOK) / float64(rerankApplicable))
	}
	rerankHealth := map[string]any{
		"applicable": rerankApplicable,
		"ok":         rerankOK,
		"okRate":     rerankRate,
	}

	summary["channels"] = channels
	summary["channelMetrics"] = summarizeByChannel(rows)
	summary["routing"] = routing
	summary["sourceEvidence"] = evidence
	summary["rerank"] = rerankHealth
	summary["rerankStatuses"] = rerankStatuses
	summary["elapsedMs"] = latency
	summary["manualReview"] = manualReview
	summary["generationFailures"] = generationFailures
	summary["withoutReference"] = withoutReference
	return summary
}

func summarizeByChannel(rows []model.RagEvalResult) map[string]map[string]float64 {
	grouped := make(map[string][]model.RagEvalResult)
	var order []string
	for _, r := range rows {
		ch := r.ActualChannel
		if ch == "" {
			ch = "UNKNOWN"
		}
		if _, exists := grouped[ch]; !exists {
			order = append(order, ch)
		}
		grouped[ch] = append(grouped[ch], r)
	}
	out := make(map[string]map[string]float64)
	for _, ch := range order {
		means := make(map[string]float64)
		for _, metric := range AllMetrics {
			var vals []float64
			for i := range grouped[ch] {
				if sc := scoreOf(&grouped[ch][i], metric); sc != nil {
					vals = append(vals, *sc)
				}
			}
			if len(vals) > 0 {
				means[metric] = round4(meanFloat64(vals))
			}
		}
		if len(means) > 0 {
			out[ch] = means
		}
	}
	return out
}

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

	left := make(map[string]model.RagEvalResult, len(beforeRows))
	for _, r := range beforeRows {
		left[resultMatchKey(&r)] = r
	}

	changes := make([]map[string]any, 0)
	matchedBefore := make(map[string][]float64)
	matchedAfter := make(map[string][]float64)
	improved := 0
	regressed := 0
	unchanged := 0

	for _, newRow := range afterRows {
		key := resultMatchKey(&newRow)
		oldRow, found := left[key]
		if !found {
			continue
		}
		delta := make(map[string]float64)
		sumDelta := 0.0
		cntDelta := 0
		for _, metric := range AllMetrics {
			oldVal := scoreOf(&oldRow, metric)
			newVal := scoreOf(&newRow, metric)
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
			"beforeScores":   allScoresMap(&oldRow),
			"afterScores":    allScoresMap(&newRow),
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

func scoreOf(row *model.RagEvalResult, metric string) *float64 {
	switch metric {
	case MetricFaithfulness:
		return row.Faithfulness
	case MetricResponseRelevancy:
		return row.ResponseRelevancy
	case MetricContextPrecision:
		return row.ContextPrecision
	case MetricContextRecall:
		return row.ContextRecall
	case MetricFactualCorrectness:
		return row.FactualCorrectness
	default:
		return nil
	}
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

func parseContextSnippets(rawJSON string, fallbackSources []*aiv1.SourceCitation) []ContextSnippet {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed != "" && trimmed != "[]" {
		var rawItems []map[string]any
		if err := json.Unmarshal([]byte(trimmed), &rawItems); err == nil && len(rawItems) > 0 {
			out := make([]ContextSnippet, 0, len(rawItems))
			for _, m := range rawItems {
				docID := firstString(m, "docId", "doc_id")
				product := firstString(m, "product")
				title := firstString(m, "title")
				sourceURL := firstString(m, "sourceUrl", "source_url", "url")
				text := firstString(m, "text", "snippet", "content")
				score := firstFloat(m, "score")
				out = append(out, ContextSnippet{
					DocID:     docID,
					Product:   product,
					Title:     title,
					SourceURL: sourceURL,
					Text:      text,
					Score:     score,
				})
			}
			return out
		}
	}
	if len(fallbackSources) > 0 {
		out := make([]ContextSnippet, 0, len(fallbackSources))
		for _, src := range fallbackSources {
			out = append(out, ContextSnippet{
				DocID:     src.GetDocId(),
				Product:   src.GetProduct(),
				Title:     src.GetTitle(),
				SourceURL: src.GetUrl(),
				Text:      src.GetSnippet(),
				Score:     src.GetScore(),
			})
		}
		return out
	}
	return []ContextSnippet{}
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s, isStr := v.(string); isStr && s != "" {
				return s
			}
		}
	}
	return ""
}

func firstFloat(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch n := v.(type) {
			case float64:
				return n
			case int:
				return float64(n)
			}
		}
	}
	return 0
}

func parseJSONObject(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func parseJSONObjectList(raw string) []map[string]any {
	if strings.TrimSpace(raw) == "" {
		return []map[string]any{}
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(raw), &list); err != nil || list == nil {
		return []map[string]any{}
	}
	return list
}

func parseStringSlice(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil || list == nil {
		return []string{}
	}
	return list
}

func stripAllWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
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

func percentileInt64(sorted []int64, ratio float64) any {
	if len(sorted) == 0 {
		return nil
	}
	idx := int(math.Ceil(float64(len(sorted))*ratio)) - 1
	if idx < 0 {
		idx = 0
	} else if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func round4(v float64) float64 {
	return math.Round(v*10000.0) / 10000.0
}
