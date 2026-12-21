package eval

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
)

// ListRuns 分页查询评测批次列表。
func (s *Service) ListRuns(ctx context.Context, runType, status, datasetID string, page, size int) (*PageResponse[RunResponse], error) {
	q := s.db.WithContext(ctx).Model(&model.RagEvalRun{})
	if rt := strings.TrimSpace(runType); rt != "" {
		q = q.Where("run_type = ?", rt)
	}
	if st := strings.TrimSpace(status); st != "" {
		q = q.Where("status = ?", st)
	}
	if ds := strings.TrimSpace(datasetID); ds != "" {
		q = q.Where("dataset_id = ?", ds)
	}

	return readPage(q, page, size, 50, "created_at DESC, id DESC", toRunResponse)
}

// GetRun 查询单个评测批次详情。
func (s *Service) GetRun(ctx context.Context, runID string) (*RunResponse, error) {
	run, err := s.requireRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	dto := toRunResponse(run)
	return &dto, nil
}

// CancelRun 请求安全取消正在运行或排队中的评测批次。
func (s *Service) CancelRun(ctx context.Context, runID string) (*RunResponse, error) {
	run, err := s.requireRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !IsRunningStatus(run.Status) {
		return nil, errcode.IllegalParam("当前批次已结束，无需取消")
	}
	if err := s.requestCancel(ctx, run.RunID); err != nil {
		return nil, err
	}
	return s.GetRun(ctx, run.RunID)
}

// CompareRuns 对比同裁判指纹的两个已完成评测批次。
func (s *Service) CompareRuns(ctx context.Context, beforeRunID, afterRunID string) (*CompareResponse, error) {
	bID := strings.TrimSpace(beforeRunID)
	aID := strings.TrimSpace(afterRunID)
	if bID == "" || aID == "" {
		return nil, errcode.IllegalParam("请同时选择基线批次与对比批次")
	}
	if bID == aID {
		return nil, errcode.IllegalParam("请选择两个不同的评测批次进行对比")
	}
	beforeRun, err := s.requireRun(ctx, bID)
	if err != nil {
		return nil, err
	}
	afterRun, err := s.requireRun(ctx, aID)
	if err != nil {
		return nil, err
	}

	var beforeRows, afterRows []model.RagEvalResult
	// 对比不需要载入检索全文、工具轨迹和裁判明细。
	fields := []string{"result_id", "case_id", "trace_id", "external_id", "user_input", "actual_channel", "review_status",
		"faithfulness", "response_relevancy", "context_precision", "context_recall", "factual_correctness"}
	if err := s.db.WithContext(ctx).Select(fields).Where("run_id = ?", bID).Order("id ASC").Find(&beforeRows).Error; err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Select(fields).Where("run_id = ?", aID).Order("id ASC").Find(&afterRows).Error; err != nil {
		return nil, err
	}
	return CompareRunResults(beforeRun, beforeRows, afterRun, afterRows)
}

func (s *Service) requireRun(ctx context.Context, runID string) (*model.RagEvalRun, error) {
	id := strings.TrimSpace(runID)
	if id == "" {
		return nil, errcode.IllegalParam("评测批次编号不能为空")
	}
	var run model.RagEvalRun
	if err := s.db.WithContext(ctx).Where("run_id = ?", id).First(&run).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("评测批次不存在")
		}
		return nil, err
	}
	return &run, nil
}

func toRunResponse(r *model.RagEvalRun) RunResponse {
	return RunResponse{
		RunID:            r.RunID,
		Name:             r.Name,
		RunType:          r.RunType,
		ChannelMode:      r.ChannelMode,
		IncludeFAQBridge: r.IncludeFAQBridge,
		DatasetID:        r.DatasetID,
		Status:           r.Status,
		TotalCases:       r.TotalCases,
		GeneratedCases:   r.GeneratedCases,
		ScoredCases:      r.ScoredCases,
		FailedCases:      r.FailedCases,
		Metrics:          parseStringSlice(r.MetricsJSON),
		ConfigSnapshot:   parseJSONObject(r.ConfigSnapshotJSON),
		JudgeConfig:      parseJSONObject(r.JudgeConfigJSON),
		Summary:          parseJSONObject(r.SummaryJSON),
		ErrorMessage:     r.ErrorMessage,
		CreatedBy:        r.CreatedBy,
		StartedAt:        r.StartedAt,
		FinishedAt:       r.FinishedAt,
		CreatedAt:        r.CreatedAt,
	}
}

// WaitForRun 轮询等待某个评测批次进入终态（主要供测试与同步集成验证使用）。
func (s *Service) WaitForRun(ctx context.Context, runID string) (*RunResponse, error) {
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		run, err := s.GetRun(ctx, runID)
		if err != nil {
			return nil, err
		}
		if !IsRunningStatus(run.Status) {
			if active := s.currentRun(runID); active != nil {
				select {
				case <-active.done:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return run, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
