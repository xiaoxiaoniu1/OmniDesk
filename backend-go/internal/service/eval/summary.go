package eval

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

type metricStat struct {
	sum            float64
	scored, errors int
}

func (m *metricStat) add(value float64) {
	m.sum += value
	m.scored++
}

// 精确分位数需要保留延迟序列；其余统计只保留分子、分母和错误数。
type runSummary struct {
	metrics                          []metricStat
	byChannel                        map[string][]metricStat
	channels, rerankStatuses         map[string]int
	elapsed                          []int64
	total, faqDirect, faqBridged     int
	routingChecked, routingMatched   int
	evidenceChecked, evidencePassed  int
	rerankApplicable, rerankOK       int
	manualReview, generationFailures int
	withoutReference                 int
}

func newSummary() *runSummary {
	return &runSummary{
		metrics:        make([]metricStat, len(AllMetrics)),
		byChannel:      make(map[string][]metricStat),
		channels:       make(map[string]int),
		rerankStatuses: make(map[string]int),
	}
}

// SummarizeResults 计算整批评测结果的聚合指标、通道分布、分流准确率、证据通过率与延迟分位。
func SummarizeResults(rows []model.RagEvalResult) map[string]any {
	s := newSummary()
	s.addRows(rows)
	return s.report()
}

func summarizeRun(db *gorm.DB, runID string) ([]byte, error) {
	s := newSummary()
	var batch []model.RagEvalResult
	err := db.Select("id", "actual_channel", "faq_bridged", "routing_matched", "source_evidence_passed",
		"review_status", "reference_answer", "rerank_status", "elapsed_ms", "errors_json", "faithfulness",
		"response_relevancy", "context_precision", "context_recall", "factual_correctness").
		Where("run_id = ?", runID).FindInBatches(&batch, 256, func(_ *gorm.DB, _ int) error {
		s.addRows(batch)
		return nil
	}).Error
	if err != nil {
		return nil, err
	}
	return json.Marshal(s.report())
}

func (s *runSummary) addRows(rows []model.RagEvalResult) {
	s.total += len(rows)
	for i := range rows {
		row := &rows[i]
		ch := cmp.Or(row.ActualChannel, "UNKNOWN")
		s.channels[ch]++
		if ch == ChannelFAQDirect {
			s.faqDirect++
		}
		if row.FAQBridged {
			s.faqBridged++
		}
		if row.RoutingMatched != nil {
			s.routingChecked++
			if *row.RoutingMatched {
				s.routingMatched++
			}
		}
		if row.SourceEvidencePassed != nil {
			s.evidenceChecked++
			if *row.SourceEvidencePassed {
				s.evidencePassed++
			}
		}
		switch row.ReviewStatus {
		case "MANUAL":
			s.manualReview++
		case "GENERATION_FAILURE":
			s.generationFailures++
		}
		if strings.TrimSpace(row.ReferenceAnswer) == "" {
			s.withoutReference++
		}
		rerank := cmp.Or(row.RerankStatus, "NOT_APPLICABLE")
		s.rerankStatuses[rerank]++
		switch rerank {
		case "RERANKED", "TIMEOUT", "UNAVAILABLE", "INVALID_RESPONSE", "BUSY":
			s.rerankApplicable++
			if rerank == "RERANKED" {
				s.rerankOK++
			}
		}
		if row.ElapsedMs >= 0 {
			s.elapsed = append(s.elapsed, row.ElapsedMs)
		}
		s.addScores(ch, row)
	}
}

func (s *runSummary) addScores(channel string, row *model.RagEvalResult) {
	group := s.byChannel[channel]
	if group == nil {
		group = make([]metricStat, len(AllMetrics))
		s.byChannel[channel] = group
	}
	errs := parseJSONObject(row.ErrorsJSON)
	for i, metric := range AllMetrics {
		if sc := scoreOf(row, metric); sc != nil {
			s.metrics[i].add(*sc)
			group[i].add(*sc)
		}
		if _, ok := errs[metric]; ok {
			s.metrics[i].errors++
		}
	}
}

func checkedRate(matched, checked int) any {
	if checked == 0 {
		return nil
	}
	return round4(float64(matched) / float64(checked))
}

func (s *runSummary) report() map[string]any {
	metrics := make(map[string]any, len(AllMetrics))
	for j, name := range AllMetrics {
		stat := s.metrics[j]
		var mean any
		if stat.scored > 0 {
			mean = round4(stat.sum / float64(stat.scored))
		}
		metrics[name] = map[string]any{"mean": mean, "scored": stat.scored, "errors": stat.errors}
	}
	byChannel := make(map[string]map[string]float64)
	for channel, group := range s.byChannel {
		means := make(map[string]float64)
		for j, stat := range group {
			if stat.scored > 0 {
				means[AllMetrics[j]] = round4(stat.sum / float64(stat.scored))
			}
		}
		if len(means) > 0 {
			byChannel[channel] = means
		}
	}
	slices.Sort(s.elapsed)
	return map[string]any{
		"total":          s.total,
		"metrics":        metrics,
		"channels":       s.channels,
		"channelMetrics": byChannel,
		"routing": map[string]any{
			"checked":         s.routingChecked,
			"matched":         s.routingMatched,
			"accuracy":        checkedRate(s.routingMatched, s.routingChecked),
			"faqDirectCount":  s.faqDirect,
			"faqDirectRate":   round4(float64(s.faqDirect) / float64(max(1, s.total))),
			"faqBridgedCount": s.faqBridged,
			"faqBridgedRate":  round4(float64(s.faqBridged) / float64(max(1, s.total))),
		},
		"sourceEvidence": map[string]any{
			"checked":  s.evidenceChecked,
			"passed":   s.evidencePassed,
			"passRate": checkedRate(s.evidencePassed, s.evidenceChecked),
		},
		"rerank": map[string]any{
			"applicable": s.rerankApplicable,
			"ok":         s.rerankOK,
			"okRate":     checkedRate(s.rerankOK, s.rerankApplicable),
		},
		"rerankStatuses":     s.rerankStatuses,
		"elapsedMs":          map[string]any{"p50": percentileInt64(s.elapsed, 0.5), "p95": percentileInt64(s.elapsed, 0.95)},
		"manualReview":       s.manualReview,
		"generationFailures": s.generationFailures,
		"withoutReference":   s.withoutReference,
	}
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
