package eval_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/eval"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"gorm.io/gorm"
)

type blockingAI struct {
	mockEvalAI
	generating chan struct{}
	judging    chan struct{}
	calls      atomic.Int32
}

func (ai *blockingAI) StreamAgentReply(ctx context.Context, req *aiv1.AgentReplyRequest, send func(*aiv1.AgentReplyEvent) error) error {
	if ai.generating == nil {
		return ai.mockEvalAI.StreamAgentReply(ctx, req, send)
	}
	ai.calls.Add(1)
	select {
	case ai.generating <- struct{}{}:
	case <-ctx.Done():
	}
	<-ctx.Done()
	return ctx.Err()
}

func (ai *blockingAI) ScoreRagBatch(ctx context.Context, _ *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	ai.calls.Add(1)
	select {
	case ai.judging <- struct{}{}:
	case <-ctx.Done():
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func runFixture(t *testing.T, env *testutil.Env, ai port.AiEnginePort) (*eval.Service, eval.StartRunRequest) {
	t.Helper()
	svc := eval.NewService(env.DB, env.RDB, config.EvalConfig{Enabled: true, ScoreConcurrency: 2}, nil, ai, nil)
	t.Cleanup(svc.Close)
	ctx := context.Background()
	ds, err := svc.CreateDataset(ctx, "runner", "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"first", "second", "third"} {
		if _, err := svc.CreateCase(ctx, ds.DatasetID, eval.CaseSaveRequest{Question: q, ExternalID: q}); err != nil {
			t.Fatal(err)
		}
	}
	return svc, eval.StartRunRequest{DatasetID: ds.DatasetID}
}

func TestOneAdmissionAcrossInstancesAndRemoteCancel(t *testing.T) {
	env := testutil.NewEnv(t)
	ai := &blockingAI{generating: make(chan struct{}, 3)}
	a, req := runFixture(t, env, ai)
	b := eval.NewService(env.DB, env.RDB, config.EvalConfig{Enabled: true, ScoreConcurrency: 2}, nil, ai, nil)
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type accepted struct {
		run           *eval.RunResponse
		owner, remote *eval.Service
	}
	winners := make(chan accepted, 12)
	var wg sync.WaitGroup
	for i := range cap(winners) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			owner, remote := a, b
			if i%2 == 1 {
				owner, remote = b, a
			}
			submit, stop := context.WithCancel(ctx)
			defer stop()
			if run, err := owner.StartOfflineRun(submit, req, "admin"); err == nil {
				winners <- accepted{run, owner, remote}
			}
		}()
	}
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("accepted %d starts", len(winners))
	}
	winner := <-winners
	for range 2 {
		select {
		case <-ai.generating:
		case <-ctx.Done():
			t.Fatal("generation did not start concurrently")
		}
	}
	if n, err := winner.remote.RecoverOrphanRuns(ctx, 0); err != nil || n != 0 {
		t.Fatalf("recovered live run %d %v", n, err)
	}
	if _, err := winner.remote.CancelRun(ctx, winner.run.RunID); err != nil {
		t.Fatal(err)
	}
	final, err := winner.owner.WaitForRun(ctx, winner.run.RunID)
	if err != nil || final.Status != eval.StatusCancelled || final.FinishedAt == nil || ai.calls.Load() != 2 {
		t.Fatalf("cancelled run %+v %v calls=%d", final, err, ai.calls.Load())
	}
	page, err := a.ListRuns(ctx, "", "", "", 1, 20)
	if err != nil || page.Total != 1 || env.MiniRedis.Exists(eval.RunLockKey) || env.MiniRedis.Exists(eval.RunCancelKeyPrefix+winner.run.RunID) {
		t.Fatalf("leaked submissions or keys %v %v", page, err)
	}
}

func TestCloseDuringAdmissionReleasesLeaseWithoutQueuing(t *testing.T) {
	env := testutil.NewEnv(t)
	svc, req := runFixture(t, env, &mockEvalAI{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{})
	if err := env.DB.Callback().Create().Before("gorm:begin_transaction").Register("test:pause_run_insert", func(tx *gorm.DB) {
		if tx.Statement.Table == "rag_eval_run" {
			close(entered)
			<-tx.Statement.Context.Done()
		}
	}); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := svc.StartOfflineRun(ctx, req, "admin")
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("submission returned before insert: %v", err)
	case <-ctx.Done():
		t.Fatal("submission never reached insert")
	}
	svc.Close()
	if err := <-result; !errors.Is(err, context.Canceled) || ctx.Err() != nil {
		t.Fatalf("submission error %v, request error %v", err, ctx.Err())
	}
	page, err := svc.ListRuns(ctx, "", "", "", 1, 20)
	if err != nil || page.Total != 0 || env.MiniRedis.Exists(eval.RunLockKey) {
		t.Fatalf("unfinished admission: %+v %v", page, err)
	}
}

func TestCloseDuringScoreJoinsWorkersAndPreventsResubmission(t *testing.T) {
	env := testutil.NewEnv(t)
	ai := &blockingAI{judging: make(chan struct{}, 1)}
	svc, req := runFixture(t, env, ai)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := svc.StartOfflineRun(ctx, req, "admin")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ai.judging:
	case <-ctx.Done():
		t.Fatal("score not started")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); svc.Close() }()
	}
	wg.Wait()
	final, err := svc.GetRun(ctx, run.RunID)
	if err != nil || final.Status != eval.StatusCancelled || final.GeneratedCases != 3 || final.ScoredCases != 0 || ai.calls.Load() != 1 {
		t.Fatalf("final %+v err=%v calls=%d", final, err, ai.calls.Load())
	}
	if env.MiniRedis.Exists(eval.RunLockKey) {
		t.Fatal("lease after Close")
	}
	if _, err := svc.StartOfflineRun(ctx, req, "admin"); err == nil {
		t.Fatal("started after Close")
	}
	if n, err := svc.RecoverOrphanRuns(ctx, 0); err != nil || n != 0 {
		t.Fatalf("orphan count %d %v", n, err)
	}
}

type fallbackJudge struct{ mockEvalAI }

func (ai *fallbackJudge) ScoreRagBatch(ctx context.Context, req *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error) {
	if len(req.Samples) > 1 || req.Samples[0].UserInput == "second" {
		return nil, errors.New("transient")
	}
	return ai.mockEvalAI.ScoreRagBatch(ctx, req)
}

func TestJudgeFallbackPreservesOrderAndMaskedScores(t *testing.T) {
	env := testutil.NewEnv(t)
	svc, req := runFixture(t, env, &fallbackJudge{mockEvalAI{fingerprint: "fp", scoreVal: 0.7}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := svc.StartOfflineRun(ctx, req, "admin")
	if err != nil {
		t.Fatal(err)
	}
	final, err := svc.WaitForRun(ctx, run.RunID)
	if err != nil || final.Status != eval.StatusPartialFailed || final.ScoredCases != 3 || final.FailedCases != 1 || len(final.Metrics) != 5 {
		t.Fatalf("final %+v %v", final, err)
	}
	page, err := svc.ListResults(ctx, run.RunID, "", "", "", nil, "", 1, 10)
	if err != nil || len(page.Items) != 3 {
		t.Fatalf("results %+v %v", page, err)
	}
	for i, id := range []string{"first", "second", "third"} {
		row := page.Items[i]
		if row.ExternalID != id {
			t.Fatalf("out of order: %v", row.ExternalID)
		}
		if i == 1 {
			if row.Errors["judge"] != "ScoreRPCError" || row.Faithfulness != nil {
				t.Errorf("error result %+v", row)
			}
		} else if row.FactualCorrectness == nil || *row.FactualCorrectness != 0.7 || row.MetricDetails["judge"] != "ok" {
			t.Errorf("score %+v", row)
		}
	}
}

func TestScoreWriteFailureRollsBackBatchAndProgress(t *testing.T) {
	env := testutil.NewEnv(t)
	svc, req := runFixture(t, env, &mockEvalAI{fingerprint: "fp", scoreVal: 0.7})
	if err := env.DB.Exec("CREATE TRIGGER reject_second BEFORE UPDATE ON rag_eval_result WHEN OLD.external_id = 'second' BEGIN SELECT RAISE(ABORT,'test'); END").Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := svc.StartOfflineRun(ctx, req, "admin")
	if err != nil {
		t.Fatal(err)
	}
	final, err := svc.WaitForRun(ctx, run.RunID)
	if err != nil || final.Status != eval.StatusFailed || final.GeneratedCases != 3 || final.ScoredCases != 0 {
		t.Fatalf("final %+v %v", final, err)
	}
	var count int64
	if err := env.DB.Model(&model.RagEvalResult{}).Where("faithfulness IS NOT NULL").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("partial writes %d %v", count, err)
	}
}
