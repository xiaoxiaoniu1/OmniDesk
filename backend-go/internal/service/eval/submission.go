package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
)

type runInput struct {
	run    model.RagEvalRun
	cases  []model.RagEvalCase
	traces []model.RagEvalTrace
}

func newRun(name, operator string, metrics []string, count int) model.RagEvalRun {
	raw, _ := json.Marshal(metrics)
	return model.RagEvalRun{
		RunID:              ids.NewID(),
		Name:               name,
		CreatedBy:          strings.TrimSpace(operator),
		CreatedAt:          time.Now(),
		Status:             StatusQueued,
		TotalCases:         count,
		MetricsJSON:        string(raw),
		ConfigSnapshotJSON: "{}",
		JudgeConfigJSON:    "{}",
		SummaryJSON:        "{}",
	}
}

// StartOfflineRun 发起离线数据集基准评测并在后台异步执行。
func (s *Service) StartOfflineRun(ctx context.Context, req StartRunRequest, operator string) (*RunResponse, error) {
	ds, err := s.requireDataset(ctx, req.DatasetID)
	if err != nil {
		return nil, err
	}
	trimmedName := strings.TrimSpace(req.Name)
	if utf8.RuneCountInString(trimmedName) > 128 {
		return nil, errcode.IllegalParam("批次名称不能超过 128 字")
	}

	mode := strings.ToUpper(strings.TrimSpace(req.ChannelMode))
	if mode == "" {
		mode = "DUAL_CHANNEL"
	}
	if _, ok := validChannelModes[mode]; !ok {
		return nil, errcode.IllegalParam("通道模式仅支持 DUAL_CHANNEL 或 RAG_ONLY")
	}
	if req.Limit != nil && *req.Limit <= 0 {
		return nil, errcode.IllegalParam("评测条数上限必须大于 0")
	}

	includeBridge := true
	if req.IncludeFAQBridge != nil {
		includeBridge = *req.IncludeFAQBridge
	}
	metrics := sanitizeMetrics(req.Metrics, AllMetrics)

	casesQuery := s.db.WithContext(ctx).Where("dataset_id = ? AND enabled = ?", ds.DatasetID, true).Order("id ASC")
	if req.Limit != nil && *req.Limit > 0 {
		casesQuery = casesQuery.Limit(*req.Limit)
	}
	var cases []model.RagEvalCase
	if err := casesQuery.Find(&cases).Error; err != nil {
		return nil, err
	}
	if len(cases) == 0 {
		return nil, errcode.IllegalParam("所选数据集暂无启用的评测用例")
	}

	now := time.Now()
	finalName := trimmedName
	if finalName == "" {
		finalName = fmt.Sprintf("%s-%s", clipEvalStr(ds.Name, 110), now.Format("0102-1504"))
	}

	run := newRun(finalName, operator, metrics, len(cases))
	run.RunType, run.ChannelMode, run.IncludeFAQBridge = RunTypeOffline, mode, includeBridge
	run.DatasetID = &ds.DatasetID
	return s.submit(ctx, runInput{run: run, cases: cases})
}

// StartOnlineSampleRun 发起线上真实问答 Trace 无参考抽样评测并在后台异步执行。
func (s *Service) StartOnlineSampleRun(ctx context.Context, req OnlineSampleRequest, operator string) (*RunResponse, error) {
	trimmedName := strings.TrimSpace(req.Name)
	if utf8.RuneCountInString(trimmedName) > 128 {
		return nil, errcode.IllegalParam("批次名称不能超过 128 字")
	}

	var traces []model.RagEvalTrace
	var cleanIDs []string
	seenID := make(map[string]struct{})
	for _, id := range req.TraceIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" {
			if _, dup := seenID[trimmed]; !dup && len(cleanIDs) < 50 {
				seenID[trimmed] = struct{}{}
				cleanIDs = append(cleanIDs, trimmed)
			}
		}
	}

	if len(cleanIDs) > 0 {
		if err := s.db.WithContext(ctx).
			Where("trace_id IN ?", cleanIDs).
			Order("created_at DESC, id DESC").
			Find(&traces).Error; err != nil {
			return nil, err
		}
	} else {
		if req.SampleSize != nil && (*req.SampleSize <= 0 || *req.SampleSize > 50) {
			return nil, errcode.IllegalParam("抽样条数必须在 1 到 50 之间")
		}
		sampleLimit := 10
		if req.SampleSize != nil {
			sampleLimit = *req.SampleSize
		}

		q, err := s.traceQuery(ctx, req.Channel, req.Feedback, req.AnswerStatus, req.FAQBridged, req.StartTime, req.EndTime)
		if err != nil {
			return nil, err
		}
		// 只抽取最近 500 条的主键，白盒详情仅为最终选中的样本加载。
		var candidates []int64
		if err := q.Order("created_at DESC, id DESC").Limit(500).Pluck("id", &candidates).Error; err != nil {
			return nil, err
		}
		rand.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
		selected := candidates[:min(sampleLimit, len(candidates))]
		if len(selected) > 0 {
			if err := s.db.WithContext(ctx).Where("id IN ?", selected).Find(&traces).Error; err != nil {
				return nil, err
			}
			order := make(map[int64]int, len(selected))
			for i, id := range selected {
				order[id] = i
			}
			slices.SortFunc(traces, func(a, b model.RagEvalTrace) int { return order[a.ID] - order[b.ID] })
		}
	}

	if len(traces) == 0 {
		return nil, errcode.IllegalParam("没有符合条件的线上问答 Trace 样本可供评测")
	}
	if trimmedName == "" {
		trimmedName = "线上抽样评测-" + time.Now().Format("0102-1504")
	}
	run := newRun(trimmedName, operator, sanitizeMetrics(req.Metrics, OnlineDefaultMetrics), len(traces))
	run.RunType, run.ChannelMode, run.IncludeFAQBridge = RunTypeOnline, "DUAL_CHANNEL", true
	return s.submit(ctx, runInput{run: run, traces: traces})
}

func sanitizeMetrics(requested []string, defaults []string) []string {
	var metrics []string
	for _, raw := range requested {
		m := strings.TrimSpace(raw)
		if slices.Contains(AllMetrics, m) && !slices.Contains(metrics, m) {
			metrics = append(metrics, m)
		}
	}
	if len(metrics) == 0 {
		return slices.Clone(defaults)
	}
	return metrics
}
