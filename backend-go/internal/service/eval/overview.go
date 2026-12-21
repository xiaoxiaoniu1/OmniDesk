package eval

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
)

// Health 查询 Python RAGAS 裁判引擎健康状态与裁判模型指纹。
func (s *Service) Health(ctx context.Context) (*HealthResponse, error) {
	if s.aiEngine == nil {
		return &HealthResponse{
			Reachable:        false,
			SupportedMetrics: slices.Clone(AllMetrics),
			Message:          "AI 裁判引擎尚未连接",
		}, nil
	}
	resp, err := s.aiEngine.Health(ctx)
	if err != nil || resp == nil {
		return &HealthResponse{
			Reachable:        false,
			SupportedMetrics: slices.Clone(AllMetrics),
			Message:          "AI 裁判引擎暂不可达",
		}, nil
	}
	details := resp.GetDetails()
	embReachable := resp.GetEmbeddingModel() != ""
	if v, ok := details["embedding_reachable"]; ok {
		embReachable = strings.EqualFold(v, "true") || v == "1"
	}
	disableThinking := true
	if v, ok := details["disable_thinking"]; ok {
		disableThinking = strings.EqualFold(v, "true") || v == "1"
	}
	ragasVer := details["ragas_version"]
	if ragasVer == "" {
		ragasVer = "0.2"
	}
	msg := details["message"]
	if msg == "" {
		msg = resp.GetStatus()
	}
	return &HealthResponse{
		Reachable:          resp.GetOk(),
		JudgeConfigured:    resp.GetJudgeModel() != "",
		JudgeModel:         resp.GetJudgeModel(),
		JudgeBaseURL:       details["judge_base_url"],
		JudgeMode:          nonEmptyStr(details["judge_mode"], "openai_compatible"),
		DisableThinking:    disableThinking,
		EmbeddingURL:       details["embedding_url"],
		EmbeddingModel:     resp.GetEmbeddingModel(),
		EmbeddingReachable: embReachable,
		RagasVersion:       ragasVer,
		JudgeFingerprint:   resp.GetJudgeFingerprint(),
		SupportedMetrics:   slices.Clone(AllMetrics),
		Message:            msg,
	}, nil
}

// Overview 返回评测批次趋势、最新成功批次及近 7 天线上问答通道与反馈分布。
func (s *Service) Overview(ctx context.Context, trendLimit int) (*OverviewResponse, error) {
	safeLimit := trendLimit
	if safeLimit < 1 {
		safeLimit = 12
	} else if safeLimit > 30 {
		safeLimit = 30
	}

	var recentSucceeded []model.RagEvalRun
	if err := s.db.WithContext(ctx).
		Where("status = ?", StatusSucceeded).
		Order("created_at DESC, id DESC").
		Limit(safeLimit).
		Find(&recentSucceeded).Error; err != nil {
		return nil, err
	}

	var latestRun *RunResponse
	if len(recentSucceeded) > 0 {
		dto := toRunResponse(&recentSucceeded[0])
		latestRun = &dto
	}

	trends := make([]map[string]any, 0, len(recentSucceeded))
	for i := len(recentSucceeded) - 1; i >= 0; i-- {
		r := &recentSucceeded[i]
		trends = append(trends, map[string]any{
			"runId":       r.RunID,
			"name":        r.Name,
			"status":      r.Status,
			"runType":     r.RunType,
			"channelMode": r.ChannelMode,
			"createdAt":   r.CreatedAt,
			"summary":     parseJSONObject(r.SummaryJSON),
		})
	}

	var runningCount int64
	if err := runningRuns(s.db.WithContext(ctx)).
		Count(&runningCount).Error; err != nil {
		return nil, err
	}

	var datasetCount int64
	if err := s.db.WithContext(ctx).Model(&model.RagEvalDataset{}).Count(&datasetCount).Error; err != nil {
		return nil, err
	}

	sevenDaysAgo := time.Now().AddDate(0, 0, -7)
	var recentTraces []struct {
		Channel, Feedback string
		N                 int64
	}
	if err := s.db.WithContext(ctx).Model(&model.RagEvalTrace{}).
		Select("channel, feedback, COUNT(*) AS n").Group("channel, feedback").Order("MIN(id) ASC").
		Where("created_at >= ?", sevenDaysAgo).
		Find(&recentTraces).Error; err != nil {
		return nil, err
	}

	chCounts := make(map[string]int64)
	var chOrder []string
	fbCounts := make(map[string]int64)
	var fbOrder []string
	for _, tr := range recentTraces {
		ch := nonEmptyStr(tr.Channel, "UNKNOWN")
		if _, exists := chCounts[ch]; !exists {
			chOrder = append(chOrder, ch)
		}
		chCounts[ch] += tr.N

		fb := strings.TrimSpace(tr.Feedback)
		if fb == "" {
			fb = "NONE"
		}
		if _, exists := fbCounts[fb]; !exists {
			fbOrder = append(fbOrder, fb)
		}
		fbCounts[fb] += tr.N
	}

	channelDist := make([]map[string]any, 0, len(chOrder))
	for _, ch := range chOrder {
		channelDist = append(channelDist, map[string]any{"name": ch, "cnt": chCounts[ch]})
	}
	feedbackDist := make([]map[string]any, 0, len(fbOrder))
	for _, fb := range fbOrder {
		feedbackDist = append(feedbackDist, map[string]any{"name": fb, "cnt": fbCounts[fb]})
	}

	return &OverviewResponse{
		LatestRun:                  latestRun,
		RunningCount:               int(runningCount),
		DatasetCount:               int(datasetCount),
		Trends:                     trends,
		OnlineChannelDistribution:  channelDist,
		OnlineFeedbackDistribution: feedbackDist,
	}, nil
}
