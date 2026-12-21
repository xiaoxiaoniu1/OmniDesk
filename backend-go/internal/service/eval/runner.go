package eval

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

func (s *Service) runBatch(ctx context.Context, active *activeRun, lease *redislock.Lease, in runInput) {
	defer s.release(active, lease)
	stop := s.watchRun(ctx, active, lease)
	defer stop()
	var err error
	defer func() {
		if recover() != nil {
			err = errors.New("评测执行异常")
		}
		s.finishRun(ctx, lease, &in.run, err)
	}()
	if s.cancelRequested(ctx, active.id) {
		active.cancel(context.Canceled)
		return
	}
	err = s.executeRun(ctx, &in)
}

// 与 Python 的 score_samples_with_scorers 并发上限一致，防止异常配置导致无限制扇出。
func (s *Service) batchSize() int { return min(8, s.cfg.ScoreConcurrency) }

func (s *Service) executeRun(ctx context.Context, in *runInput) error {
	run := &in.run
	cfg := generationConfig{channelMode: run.ChannelMode, includeFAQBridge: run.IncludeFAQBridge}
	phase := StatusScoring
	snapshot := map[string]any{"source": "ONLINE_TRACE_SAMPLE", "sampleCount": len(in.traces)}
	if run.RunType == RunTypeOffline {
		phase = StatusGenerating
		if s.promptReader != nil {
			cfg.prompts, cfg.revisions, _ = s.promptReader.ActivePrompts(ctx)
		}
		snapshot = map[string]any{"channelMode": run.ChannelMode, "includeFaqBridge": run.IncludeFAQBridge, "promptRevisions": cfg.revisions}
	}
	raw, _ := json.Marshal(snapshot)
	db := s.db.WithContext(ctx)
	if err := updateActive(db, run.RunID, map[string]any{
		"status": phase, "config_snapshot_json": string(raw), "started_at": time.Now(),
	}); err != nil {
		return err
	}

	// 每组按原顺序提交，评分阶段只从库中逐批读取裁判所需字段。
	for first := 0; first < run.TotalCases; {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := first + min(s.batchSize(), run.TotalCases-first)
		rows := make([]model.RagEvalResult, end-first)
		if run.RunType == RunTypeOffline {
			s.generate(ctx, cfg, run.RunID, in.cases[first:end], rows)
		} else {
			for i := range rows {
				rows[i] = buildOnlineResultRow(run.RunID, &in.traces[first+i])
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := storeGenerated(db, run, rows); err != nil {
			return err
		}
		first = end
	}
	return s.scoreResults(ctx, run)
}

// 并发数受当前批大小限制。每个协程独占一个结果槽，全部退出后才会使用本批结果。
func (s *Service) generate(ctx context.Context, cfg generationConfig, runID string, cases []model.RagEvalCase, rows []model.RagEvalResult) {
	var wg sync.WaitGroup
	wg.Add(len(cases))
	for i := range cases {
		go func() {
			defer wg.Done()
			tc := &cases[i]
			defer func() {
				if recover() != nil {
					rows[i] = buildOfflineResultRow(runID, tc, caseExecutionResult{actualChannel: ChannelError, answerStatus: "MODEL_ERROR"})
				}
			}()
			if ctx.Err() != nil {
				return
			}
			out := s.executeSingleCase(ctx, tc.Question, tc.PreviousQuestion, cfg)
			rows[i] = buildOfflineResultRow(runID, tc, out)
		}()
	}
	wg.Wait()
}

func storeGenerated(db *gorm.DB, run *model.RagEvalRun, rows []model.RagEvalResult) error {
	generated, failed := run.GeneratedCases+len(rows), run.FailedCases
	for i := range rows {
		if rows[i].ReviewStatus == "GENERATION_FAILURE" {
			failed++
		}
	}
	updates := map[string]any{"generated_cases": generated, "failed_cases": failed}
	if generated == run.TotalCases {
		updates["status"] = StatusScoring
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&rows).Error; err != nil {
			return err
		}
		return updateActive(tx, run.RunID, updates)
	}); err != nil {
		return err
	}
	run.GeneratedCases, run.FailedCases = generated, failed
	return nil
}

func (s *Service) scoreResults(ctx context.Context, run *model.RagEvalRun) error {
	db := s.db.WithContext(ctx)
	metrics := parseStringSlice(run.MetricsJSON)
	var lastID int64
	for run.ScoredCases < run.GeneratedCases {
		var rows []model.RagEvalResult
		if err := db.Select("id", "result_id", "user_input", "answer_text", "retrieved_contexts_json", "reference_answer",
			"expected_behavior", "answer_status", "actual_channel", "review_status").
			Where("run_id = ? AND id > ?", run.RunID, lastID).Order("id ASC").Limit(s.batchSize()).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return errors.New("评测结果缺失")
		}
		lastID = rows[len(rows)-1].ID
		samples := scoreSamples(rows)
		judgeConfig := run.JudgeConfigJSON
		scores := s.judge(ctx, samples, metrics, &judgeConfig)
		if err := ctx.Err(); err != nil {
			return err
		}
		scored, failed := run.ScoredCases+len(rows), run.FailedCases
		if err := db.Transaction(func(tx *gorm.DB) error {
			for i, sc := range scores {
				if err := saveScore(tx, samples[i].Id, sc); err != nil {
					return err
				}
				if len(sc.GetErrors()) > 0 {
					failed++
				}
			}
			return updateActive(tx, run.RunID, map[string]any{"scored_cases": scored, "failed_cases": failed, "judge_config_json": judgeConfig})
		}); err != nil {
			return err
		}
		run.ScoredCases, run.FailedCases, run.JudgeConfigJSON = scored, failed, judgeConfig
	}
	if ctx.Err() == nil && extractJudgeFingerprint(run.JudgeConfigJSON) == "" {
		run.JudgeConfigJSON = s.fallbackJudgeConfigJSON(ctx, run.JudgeConfigJSON)
	}
	return ctx.Err()
}

// 进度和明细同事务提交。过期执行者不能覆盖已取消或已回收批次的终态。
func updateActive(db *gorm.DB, id string, values map[string]any) error {
	res := runningRuns(db).Where("run_id = ?", id).Updates(values)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errors.New("评测批次已终止")
	}
	return nil
}

func (s *Service) finishRun(ctx context.Context, lease *redislock.Lease, run *model.RagEvalRun, runErr error) {
	// 服务停止或管理员取消时，仍给汇总与终态写入独立且有界的时间。
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	summary, summaryErr := summarizeRun(s.db.WithContext(cleanup), run.RunID)
	status, message := StatusSucceeded, ""
	switch {
	case errors.Is(context.Cause(ctx), errServiceClosing):
		status, message = StatusCancelled, errServiceClosing.Error()
	case errors.Is(context.Cause(ctx), context.Canceled) || s.cancelRequested(cleanup, run.RunID):
		status, message = StatusCancelled, manualCancel
	case errors.Is(context.Cause(ctx), redislock.ErrNotOwner) || lease.Held(cleanup) != nil:
		status, message = StatusFailed, "评测执行锁已失效"
	case runErr != nil:
		status, message = StatusFailed, "评测批次执行失败"
	case summaryErr != nil:
		status, message = StatusFailed, "评测结果汇总失败"
	case run.FailedCases > 0:
		status = StatusPartialFailed
	}
	if summaryErr != nil {
		summary = []byte("{}")
	}
	write, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	if err := updateActive(s.db.WithContext(write), run.RunID, map[string]any{
		"status": status, "finished_at": time.Now(), "error_message": message,
		"judge_config_json": run.JudgeConfigJSON, "summary_json": string(summary),
	}); err != nil {
		logger.L().Error("评测终态写入失败", zap.String("runId", run.RunID))
	}
	if s.rdb != nil {
		if err := s.rdb.Del(cleanup, RunCancelKeyPrefix+run.RunID).Err(); err != nil {
			logger.L().Warn("评测取消标记清除失败", zap.String("runId", run.RunID))
		}
	}
}
