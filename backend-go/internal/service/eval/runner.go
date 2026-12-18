package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
)

const runLockTTL = 30 * time.Minute

type caseExecutionResult struct {
	rewrittenQueries  []string
	intent            string
	retrievalStrategy string
	agentTraceJSON    string
	actualChannel     string
	matchedFAQID      *string
	faqBridged        bool
	answerStatus      string
	answerText        string
	contexts          []ContextSnippet
	usedSourceIDs     []string
	rerankStatus      string
	elapsedMs         int64
	rerankMs          int64
}

func (s *Service) submitOfflineAsync(run model.RagEvalRun, cases []model.RagEvalCase) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.executeOfflineRun(s.bgCtx, run, cases)
	}()
}

func (s *Service) submitOnlineAsync(run model.RagEvalRun, traces []model.RagEvalTrace) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.executeOnlineSampleRun(s.bgCtx, run, traces)
	}()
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
			return run, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) executeOfflineRun(ctx context.Context, run model.RagEvalRun, cases []model.RagEvalCase) {
	unlock, ok := s.tryAcquireRunLock(ctx, run.RunID)
	if !ok {
		s.finishRunFailed(ctx, run.RunID, 0, 0, 0, "{}", "已有评测批次正在运行，请稍后重试")
		return
	}
	defer func() {
		s.clearCancelFlag(ctx, run.RunID)
		unlock()
	}()

	if s.isCancelled(ctx, run.RunID) {
		s.finishRunCancelled(ctx, run.RunID, 0, 0, 0, "{}")
		return
	}

	var promptRevs map[string]string
	if s.promptReader != nil {
		_, revs, _ := s.promptReader.ActivePrompts(ctx)
		promptRevs = revs
	}
	snapshotBytes, _ := json.Marshal(map[string]any{
		"channelMode":      run.ChannelMode,
		"includeFaqBridge": run.IncludeFAQBridge,
		"promptRevisions":  promptRevs,
	})
	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("run_id = ?", run.RunID).
		Updates(map[string]any{
			"status":               StatusGenerating,
			"total_cases":          len(cases),
			"config_snapshot_json": string(snapshotBytes),
			"started_at":           now,
		}).Error

	generated := 0
	scored := 0
	failed := 0
	judgeConfigJSON := "{}"

	rows := make([]model.RagEvalResult, 0, len(cases))
	for i := range cases {
		if ctx.Err() != nil || s.isCancelled(ctx, run.RunID) {
			s.finishRunCancelled(ctx, run.RunID, generated, scored, failed, judgeConfigJSON)
			return
		}
		tc := &cases[i]
		exec := s.executeSingleCase(ctx, tc.Question, tc.PreviousQuestion, run.ChannelMode, run.IncludeFAQBridge)
		row := buildOfflineResultRow(run.RunID, tc, exec)
		if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
			s.finishRunFailed(ctx, run.RunID, generated, scored, failed, judgeConfigJSON, "评测结果落库失败")
			return
		}
		rows = append(rows, row)
		generated++
		if row.ReviewStatus == "GENERATION_FAILURE" {
			failed++
		}
		s.updateRunProgress(ctx, run.RunID, StatusGenerating, generated, scored, failed, judgeConfigJSON)
	}

	metrics := sanitizeMetrics(parseStringSlice(run.MetricsJSON), AllMetrics)
	s.updateRunProgress(ctx, run.RunID, StatusScoring, generated, scored, failed, judgeConfigJSON)
	scored, failed, judgeConfigJSON, cancelled := s.scoreResultRows(ctx, run.RunID, rows, metrics, generated, failed)
	if cancelled {
		s.finishRunCancelled(ctx, run.RunID, generated, scored, failed, judgeConfigJSON)
		return
	}
	s.finishRunSuccess(ctx, run.RunID, generated, scored, failed, judgeConfigJSON)
}

func (s *Service) executeOnlineSampleRun(ctx context.Context, run model.RagEvalRun, traces []model.RagEvalTrace) {
	unlock, ok := s.tryAcquireRunLock(ctx, run.RunID)
	if !ok {
		s.finishRunFailed(ctx, run.RunID, 0, 0, 0, "{}", "已有评测批次正在运行，请稍后重试")
		return
	}
	defer func() {
		s.clearCancelFlag(ctx, run.RunID)
		unlock()
	}()

	if s.isCancelled(ctx, run.RunID) {
		s.finishRunCancelled(ctx, run.RunID, 0, 0, 0, "{}")
		return
	}

	snapshotBytes, _ := json.Marshal(map[string]any{
		"source":      "ONLINE_TRACE_SAMPLE",
		"sampleCount": len(traces),
	})
	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("run_id = ?", run.RunID).
		Updates(map[string]any{
			"status":               StatusScoring,
			"total_cases":          len(traces),
			"config_snapshot_json": string(snapshotBytes),
			"started_at":           now,
		}).Error

	generated := 0
	scored := 0
	failed := 0
	judgeConfigJSON := "{}"

	rows := make([]model.RagEvalResult, 0, len(traces))
	for i := range traces {
		if ctx.Err() != nil || s.isCancelled(ctx, run.RunID) {
			s.finishRunCancelled(ctx, run.RunID, generated, scored, failed, judgeConfigJSON)
			return
		}
		row := buildOnlineResultRow(run.RunID, &traces[i])
		if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
			s.finishRunFailed(ctx, run.RunID, generated, scored, failed, judgeConfigJSON, "线上抽样结果落库失败")
			return
		}
		rows = append(rows, row)
		generated++
		if row.ReviewStatus == "GENERATION_FAILURE" {
			failed++
		}
	}
	s.updateRunProgress(ctx, run.RunID, StatusScoring, generated, scored, failed, judgeConfigJSON)

	metrics := sanitizeMetrics(parseStringSlice(run.MetricsJSON), OnlineDefaultMetrics)
	scored, failed, judgeConfigJSON, cancelled := s.scoreResultRows(ctx, run.RunID, rows, metrics, generated, failed)
	if cancelled {
		s.finishRunCancelled(ctx, run.RunID, generated, scored, failed, judgeConfigJSON)
		return
	}
	s.finishRunSuccess(ctx, run.RunID, generated, scored, failed, judgeConfigJSON)
}

func (s *Service) executeSingleCase(ctx context.Context, question, previousQuestion, channelMode string, includeFAQBridge bool) caseExecutionResult {
	start := time.Now()
	var bridgeCandidates []*aiv1.FaqBridgeCandidate

	// 1. 双通道模式且非指代型上文追问时，先经过 Go 内存 Bleve FAQ 引擎分流
	isFollowUp := strings.TrimSpace(previousQuestion) != "" && faqengine.IsContextDependent(question)
	if s.faqPort != nil && (strings.EqualFold(channelMode, "DUAL_CHANNEL") || includeFAQBridge) {
		decision, err := s.faqPort.MatchQuestion(ctx, "eval", "eval", question, "")
		if err == nil && decision != nil {
			if strings.EqualFold(channelMode, "DUAL_CHANNEL") && !isFollowUp && decision.DirectHit && decision.MatchedFAQ != nil {
				item := decision.MatchedFAQ
				ans := strings.TrimSpace(item.AnswerShort)
				if detail := faqengine.MeaningfulDetail(item.AnswerShort, item.AnswerDetail); detail != "" {
					ans = strings.TrimSpace(ans + "\n\n" + detail)
				}
				faqID := item.FAQID
				return caseExecutionResult{
					rewrittenQueries:  []string{},
					actualChannel:     ChannelFAQDirect,
					matchedFAQID:      &faqID,
					faqBridged:        false,
					answerStatus:      "FAQ",
					answerText:        ans,
					contexts: []ContextSnippet{{
						DocID:     "faq:" + item.FAQID,
						Product:   item.Product,
						Title:     item.Question,
						SourceURL: item.SourceURL,
						Text:      ans,
						Score:     decision.Score,
					}},
					usedSourceIDs: []string{"faq:" + item.FAQID},
					rerankStatus:  "NOT_APPLICABLE",
					elapsedMs:     time.Since(start).Milliseconds(),
				}
			}
			if includeFAQBridge && len(decision.BridgeCandidates) > 0 {
				bridgeCandidates = decision.BridgeCandidates
			}
		}
	}

	// 2. 调用 AI 引擎 StreamAgentReply 执行 RAG 检索与回答生成
	if s.aiEngine == nil {
		return caseExecutionResult{
			actualChannel: ChannelError,
			answerStatus:  "MODEL_ERROR",
			answerText:    "",
			rerankStatus:  "NOT_APPLICABLE",
			elapsedMs:     time.Since(start).Milliseconds(),
		}
	}

	var sysPrompts, promptRevs map[string]string
	if s.promptReader != nil {
		sysPrompts, promptRevs, _ = s.promptReader.ActivePrompts(ctx)
	}
	var history []*aiv1.HistoryMessage
	if prev := strings.TrimSpace(previousQuestion); prev != "" {
		history = append(history, &aiv1.HistoryMessage{
			MessageId:   "prev-q",
			Seq:         1,
			SenderType:  "CUSTOMER",
			MessageType: "TEXT",
			Content:     prev,
		})
	}

	var finalEvent *aiv1.FinalReplyResult
	var fallbackEvent *aiv1.FallbackHandoff
	var lastDeltaText string
	streamErr := s.aiEngine.StreamAgentReply(ctx, &aiv1.AgentReplyRequest{
		ConversationId:  "eval-conv",
		SessionId:       "eval-sess",
		CustomerId:      "eval-user",
		UserMessageId:   ids.NewID(),
		GenerationId:    ids.NewID(),
		UserQuestion:    question,
		History:         history,
		FaqCandidates:   bridgeCandidates,
		SystemPrompts:   sysPrompts,
		PromptRevisions: promptRevs,
		ChannelMode:     channelMode,
	}, func(ev *aiv1.AgentReplyEvent) error {
		if d := ev.GetDelta(); d != nil && d.GetCumulativeText() != "" {
			lastDeltaText = d.GetCumulativeText()
		}
		if f := ev.GetFinal(); f != nil {
			finalEvent = f
		}
		if fb := ev.GetFallback(); fb != nil {
			fallbackEvent = fb
		}
		return nil
	})

	elapsed := time.Since(start).Milliseconds()
	if streamErr != nil && finalEvent == nil && fallbackEvent == nil {
		return caseExecutionResult{
			actualChannel: ChannelError,
			answerStatus:  "MODEL_ERROR",
			answerText:    lastDeltaText,
			rerankStatus:  "NOT_APPLICABLE",
			elapsedMs:     elapsed,
		}
	}

	if fallbackEvent != nil && finalEvent == nil {
		tr := fallbackEvent.GetTrace()
		return extractFromTrace(fallbackEvent.GetMessage(), "MODEL_ERROR", ChannelError, nil, tr, elapsed)
	}

	ansText := finalEvent.GetContent()
	if detail := strings.TrimSpace(finalEvent.GetDetail()); detail != "" {
		ansText = strings.TrimSpace(ansText + "\n\n" + detail)
	}
	if ansText == "" {
		ansText = lastDeltaText
	}
	ansStatus := nonEmptyStr(finalEvent.GetAiReplyStatus(), "GENERATED")
	defaultChannel := ChannelRAGDoc
	if ansStatus == "NO_EVIDENCE" {
		defaultChannel = ChannelNoEvidence
	} else if ansStatus == "HANDOFF" {
		defaultChannel = ChannelHandoffCard
	}
	return extractFromTrace(ansText, ansStatus, defaultChannel, finalEvent.GetSources(), finalEvent.GetTrace(), elapsed)
}

func extractFromTrace(ansText, ansStatus, defaultChannel string, sources []*aiv1.SourceCitation, tr *aiv1.TraceSnapshot, fallbackElapsed int64) caseExecutionResult {
	res := caseExecutionResult{
		actualChannel:  defaultChannel,
		answerStatus:   ansStatus,
		answerText:     ansText,
		agentTraceJSON: "[]",
		rerankStatus:   "NOT_APPLICABLE",
		elapsedMs:      fallbackElapsed,
	}
	if tr != nil {
		if tr.GetChannel() != "" {
			res.actualChannel = tr.GetChannel()
		}
		res.intent = tr.GetIntent()
		res.retrievalStrategy = tr.GetRetrievalStrategy()
		res.rewrittenQueries = tr.GetRewrittenQueries()
		if strings.TrimSpace(tr.GetAgentTraceJson()) != "" {
			res.agentTraceJSON = tr.GetAgentTraceJson()
		}
		res.contexts = parseContextSnippets(tr.GetRetrievedContextsJson(), sources)
		res.usedSourceIDs = tr.GetUsedSourceIds()
		if tr.GetAnswerStatus() != "" {
			res.answerStatus = tr.GetAnswerStatus()
		}
		if tr.GetRerankStatus() != "" {
			res.rerankStatus = tr.GetRerankStatus()
		}
		if tr.GetElapsedMs() > 0 {
			res.elapsedMs = tr.GetElapsedMs()
		}
		res.rerankMs = tr.GetRerankMs()
		res.faqBridged = tr.GetFaqBridged()
	} else {
		res.contexts = parseContextSnippets("", sources)
	}
	if len(res.usedSourceIDs) == 0 && len(sources) > 0 {
		for _, src := range sources {
			if src.GetDocId() != "" {
				res.usedSourceIDs = append(res.usedSourceIDs, src.GetDocId())
			}
		}
	}
	return res
}

func buildOfflineResultRow(runID string, tc *model.RagEvalCase, exec caseExecutionResult) model.RagEvalResult {
	caseID := tc.CaseID
	extID := tc.ExternalID
	if strings.TrimSpace(extID) == "" {
		extID = tc.CaseID
	}
	userInput := tc.Question
	if prev := strings.TrimSpace(tc.PreviousQuestion); prev != "" && faqengine.IsContextDependent(tc.Question) {
		userInput = prev + "\n" + tc.Question
	}

	rewrittenBytes, _ := json.Marshal(nonNilSlice(exec.rewrittenQueries))
	contextsBytes, _ := json.Marshal(nonNilSlice(exec.contexts))
	usedBytes, _ := json.Marshal(nonNilSlice(exec.usedSourceIDs))

	var evidencePassed *bool
	missingJSON := "[]"
	expectedEvidence := parseStringSlice(tc.EvidenceJSON)
	if tc.ExpectedBehavior == "ANSWER" && len(expectedEvidence) > 0 {
		missing := CheckMissingEvidence(tc.GoldenDocID, expectedEvidence, exec.contexts)
		passed := len(missing) == 0
		evidencePassed = &passed
		mb, _ := json.Marshal(missing)
		missingJSON = string(mb)
	}

	return model.RagEvalResult{
		ResultID:              ids.NewID(),
		RunID:                 runID,
		CaseID:                &caseID,
		ExternalID:            extID,
		TraceID:               nil,
		UserInput:             userInput,
		PreviousQuestion:      tc.PreviousQuestion,
		RewrittenQueriesJSON:  string(rewrittenBytes),
		Intent:                clipEvalStr(exec.intent, 32),
		RetrievalStrategy:     clipEvalStr(exec.retrievalStrategy, 32),
		AgentTraceJSON:        nonEmptyStr(exec.agentTraceJSON, "[]"),
		ExpectedChannel:       tc.ExpectedChannel,
		ActualChannel:         clipEvalStr(exec.actualChannel, 32),
		RoutingMatched:        MatchesExpectedChannel(tc.ExpectedChannel, exec.actualChannel),
		ExpectedBehavior:      tc.ExpectedBehavior,
		MatchedFAQID:          exec.matchedFAQID,
		FAQBridged:            exec.faqBridged,
		AnswerStatus:          clipEvalStr(exec.answerStatus, 32),
		AnswerText:            exec.answerText,
		ReferenceAnswer:       tc.ReferenceAnswer,
		RetrievedContextsJSON: string(contextsBytes),
		UsedSourceIDsJSON:     string(usedBytes),
		RerankStatus:          clipEvalStr(nonEmptyStr(exec.rerankStatus, "NOT_APPLICABLE"), 32),
		ElapsedMs:             exec.elapsedMs,
		RerankMs:              exec.rerankMs,
		SourceEvidencePassed:  evidencePassed,
		MissingEvidenceJSON:   missingJSON,
		MetricDetailsJSON:     "{}",
		ErrorsJSON:            "{}",
		ReviewStatus:          initialReviewStatus(tc.ExpectedBehavior, exec.answerStatus),
		ReviewNote:            "",
		CreatedAt:             time.Now(),
	}
}

func buildOnlineResultRow(runID string, tr *model.RagEvalTrace) model.RagEvalResult {
	traceID := tr.TraceID
	shortID := traceID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	return model.RagEvalResult{
		ResultID:              ids.NewID(),
		RunID:                 runID,
		CaseID:                nil,
		ExternalID:            "trace-" + shortID,
		TraceID:               &traceID,
		UserInput:             tr.UserQuestion,
		PreviousQuestion:      "",
		RewrittenQueriesJSON:  nonEmptyStr(tr.RewrittenQueriesJSON, "[]"),
		Intent:                tr.Intent,
		RetrievalStrategy:     tr.RetrievalStrategy,
		AgentTraceJSON:        nonEmptyStr(tr.AgentTraceJSON, "[]"),
		ExpectedChannel:       "ANY",
		ActualChannel:         tr.Channel,
		RoutingMatched:        nil,
		ExpectedBehavior:      "ANSWER",
		MatchedFAQID:          tr.MatchedFAQID,
		FAQBridged:            tr.FAQBridged,
		AnswerStatus:          tr.AnswerStatus,
		AnswerText:            tr.AnswerText,
		ReferenceAnswer:       "",
		RetrievedContextsJSON: nonEmptyStr(tr.RetrievedContextsJSON, "[]"),
		UsedSourceIDsJSON:     nonEmptyStr(tr.UsedSourceIDsJSON, "[]"),
		RerankStatus:          nonEmptyStr(tr.RerankStatus, "NOT_APPLICABLE"),
		ElapsedMs:             tr.ElapsedMs,
		RerankMs:              tr.RerankMs,
		SourceEvidencePassed:  nil,
		MissingEvidenceJSON:   "[]",
		MetricDetailsJSON:     "{}",
		ErrorsJSON:            "{}",
		ReviewStatus:          initialReviewStatus("ANSWER", tr.AnswerStatus),
		ReviewNote:            "",
		CreatedAt:             time.Now(),
	}
}

func initialReviewStatus(expectedBehavior, answerStatus string) string {
	switch answerStatus {
	case "RETRIEVAL_ERROR", "MODEL_TIMEOUT", "MODEL_ERROR":
		return "GENERATION_FAILURE"
	}
	if expectedBehavior != "ANSWER" || answerStatus == "NO_EVIDENCE" {
		return "MANUAL"
	}
	return "PENDING"
}

func (s *Service) scoreResultRows(ctx context.Context, runID string, rows []model.RagEvalResult, metrics []string, generated, initialFailed int) (scored, failed int, judgeConfigJSON string, cancelled bool) {
	scored = 0
	failed = initialFailed
	judgeConfigJSON = "{}"
	batchSize := s.cfg.ScoreConcurrency
	if batchSize < 1 {
		batchSize = 4
	}
	pending := make([]model.RagEvalResult, 0, batchSize)

	for i := range rows {
		if ctx.Err() != nil || s.isCancelled(ctx, runID) {
			return scored, failed, judgeConfigJSON, true
		}
		row := rows[i]
		answerReady := row.AnswerStatus == "GENERATED" || row.AnswerStatus == "FAQ"
		if row.ReviewStatus == "GENERATION_FAILURE" || row.ExpectedBehavior != "ANSWER" || !answerReady {
			scored++
			s.updateRunProgress(ctx, runID, StatusScoring, generated, scored, failed, judgeConfigJSON)
			continue
		}
		pending = append(pending, row)
		if len(pending) >= batchSize {
			fDelta, jc := s.flushScoreBatch(ctx, pending, metrics, judgeConfigJSON)
			scored += len(pending)
			failed += fDelta
			judgeConfigJSON = jc
			pending = pending[:0]
			s.updateRunProgress(ctx, runID, StatusScoring, generated, scored, failed, judgeConfigJSON)
		}
	}
	if len(pending) > 0 {
		if ctx.Err() != nil || s.isCancelled(ctx, runID) {
			return scored, failed, judgeConfigJSON, true
		}
		fDelta, jc := s.flushScoreBatch(ctx, pending, metrics, judgeConfigJSON)
		scored += len(pending)
		failed += fDelta
		judgeConfigJSON = jc
		s.updateRunProgress(ctx, runID, StatusScoring, generated, scored, failed, judgeConfigJSON)
	}
	if judgeConfigJSON == "{}" || extractJudgeFingerprint(judgeConfigJSON) == "" {
		judgeConfigJSON = s.fallbackJudgeConfigJSON(ctx, judgeConfigJSON)
	}
	return scored, failed, judgeConfigJSON, false
}

func (s *Service) flushScoreBatch(ctx context.Context, batchRows []model.RagEvalResult, metrics []string, currentJudgeCfg string) (int, string) {
	if s.aiEngine == nil {
		for i := range batchRows {
			s.markJudgeError(ctx, batchRows[i].ResultID, "JudgeUnavailable")
		}
		return len(batchRows), currentJudgeCfg
	}

	samples := make([]*aiv1.EvalSampleInput, 0, len(batchRows))
	for i := range batchRows {
		r := &batchRows[i]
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

	resp, err := s.aiEngine.ScoreRagBatch(ctx, &aiv1.ScoreRagBatchRequest{
		Samples:        samples,
		Metrics:        metrics,
		TimeoutSeconds: float64(s.cfg.ScoreTimeoutSecs),
		Concurrency:    int32(s.cfg.ScoreConcurrency),
	})
	if err != nil {
		if len(batchRows) > 1 {
			failedDelta := 0
			jc := currentJudgeCfg
			for i := range batchRows {
				fd, nextJC := s.flushScoreBatch(ctx, batchRows[i:i+1], metrics, jc)
				failedDelta += fd
				jc = nextJC
			}
			return failedDelta, jc
		}
		s.markJudgeError(ctx, batchRows[0].ResultID, "ScoreRPCError")
		return 1, currentJudgeCfg
	}

	judgeCfg := mergeJudgeConfig(currentJudgeCfg, resp.GetJudgeConfigJson(), resp.GetJudgeFingerprint())
	byID := make(map[string]*aiv1.EvalSampleScore, len(resp.GetResults()))
	for _, item := range resp.GetResults() {
		if item != nil && strings.TrimSpace(item.GetId()) != "" {
			byID[strings.TrimSpace(item.GetId())] = item
		}
	}

	failedDelta := 0
	results := resp.GetResults()
	for idx := range batchRows {
		row := &batchRows[idx]
		sc := byID[row.ResultID]
		if sc == nil && len(results) == len(batchRows) && results[idx] != nil && strings.TrimSpace(results[idx].GetId()) == "" {
			sc = results[idx]
		}
		if sc == nil {
			failedDelta++
			s.markJudgeError(ctx, row.ResultID, "EmptyJudgeResult")
			continue
		}

		scores := sc.GetScores()
		updates := map[string]any{
			"faithfulness":        scoreMapPtr(scores, MetricFaithfulness),
			"response_relevancy":  scoreMapPtr(scores, MetricResponseRelevancy),
			"context_precision":   scoreMapPtr(scores, MetricContextPrecision),
			"context_recall":      scoreMapPtr(scores, MetricContextRecall),
			"factual_correctness": scoreMapPtr(scores, MetricFactualCorrectness),
			"metric_details_json": nonEmptyStr(sc.GetMetricDetailsJson(), "{}"),
		}
		errMap := sc.GetErrors()
		if len(errMap) > 0 {
			failedDelta++
			eb, _ := json.Marshal(errMap)
			updates["errors_json"] = string(eb)
		} else {
			updates["errors_json"] = "{}"
		}
		if rev := strings.TrimSpace(sc.GetReview()); rev != "" {
			if _, valid := validReviewStatuses[strings.ToUpper(rev)]; valid {
				updates["review_status"] = strings.ToUpper(rev)
			}
		}
		_ = s.db.WithContext(ctx).Model(&model.RagEvalResult{}).
			Where("result_id = ?", row.ResultID).
			Updates(updates).Error
	}
	return failedDelta, judgeCfg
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
	h, err := s.aiEngine.Health(ctx)
	if err != nil || h == nil || strings.TrimSpace(h.GetJudgeFingerprint()) == "" {
		return current
	}
	return mergeJudgeConfig(current, "{}", h.GetJudgeFingerprint())
}

func (s *Service) markJudgeError(ctx context.Context, resultID, errCode string) {
	b, _ := json.Marshal(map[string]string{"judge": errCode})
	_ = s.db.WithContext(ctx).Model(&model.RagEvalResult{}).
		Where("result_id = ?", resultID).
		Update("errors_json", string(b)).Error
}

func (s *Service) updateRunProgress(ctx context.Context, runID, status string, generated, scored, failed int, judgeCfg string) {
	updates := map[string]any{
		"status":          status,
		"generated_cases": generated,
		"scored_cases":    scored,
		"failed_cases":    failed,
	}
	if judgeCfg != "" && judgeCfg != "{}" {
		updates["judge_config_json"] = judgeCfg
	}
	_ = s.db.WithContext(ctx).Model(&model.RagEvalRun{}).Where("run_id = ?", runID).Updates(updates).Error
}

func (s *Service) finishRunSuccess(ctx context.Context, runID string, generated, scored, failed int, judgeCfg string) {
	var allRows []model.RagEvalResult
	_ = s.db.WithContext(ctx).Where("run_id = ?", runID).Order("id ASC").Find(&allRows).Error
	sumBytes, _ := json.Marshal(SummarizeResults(allRows))
	finalStatus := StatusSucceeded
	if failed > 0 {
		finalStatus = StatusPartialFailed
	}
	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("run_id = ?", runID).
		Updates(map[string]any{
			"status":            finalStatus,
			"generated_cases":   generated,
			"scored_cases":      scored,
			"failed_cases":      failed,
			"judge_config_json": nonEmptyStr(judgeCfg, "{}"),
			"summary_json":      string(sumBytes),
			"error_message":     "",
			"finished_at":       now,
		}).Error
}

func (s *Service) finishRunCancelled(ctx context.Context, runID string, generated, scored, failed int, judgeCfg string) {
	var partial []model.RagEvalResult
	_ = s.db.WithContext(ctx).Where("run_id = ?", runID).Order("id ASC").Find(&partial).Error
	sumBytes, _ := json.Marshal(SummarizeResults(partial))
	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("run_id = ?", runID).
		Updates(map[string]any{
			"status":            StatusCancelled,
			"generated_cases":   generated,
			"scored_cases":      scored,
			"failed_cases":      failed,
			"judge_config_json": nonEmptyStr(judgeCfg, "{}"),
			"summary_json":      string(sumBytes),
			"error_message":     "管理员已手动取消评测批次",
			"finished_at":       now,
		}).Error
}

func (s *Service) finishRunFailed(ctx context.Context, runID string, generated, scored, failed int, judgeCfg, errMsg string) {
	var partial []model.RagEvalResult
	_ = s.db.WithContext(ctx).Where("run_id = ?", runID).Order("id ASC").Find(&partial).Error
	sumBytes, _ := json.Marshal(SummarizeResults(partial))
	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("run_id = ?", runID).
		Updates(map[string]any{
			"status":            StatusFailed,
			"generated_cases":   generated,
			"scored_cases":      scored,
			"failed_cases":      failed,
			"judge_config_json": nonEmptyStr(judgeCfg, "{}"),
			"summary_json":      string(sumBytes),
			"error_message":     clipEvalStr(errMsg, 512),
			"finished_at":       now,
		}).Error
}

func (s *Service) tryAcquireRunLock(ctx context.Context, runID string) (func(), bool) {
	s.activeRunMu.Lock()
	if s.activeRunID != "" && s.activeRunID != runID {
		s.activeRunMu.Unlock()
		return nil, false
	}
	s.activeRunID = runID
	s.activeRunMu.Unlock()

	if s.rdb != nil {
		ok, err := s.rdb.SetNX(ctx, RunLockKey, runID, runLockTTL).Result()
		if err == nil && !ok {
			s.activeRunMu.Lock()
			if s.activeRunID == runID {
				s.activeRunID = ""
			}
			s.activeRunMu.Unlock()
			return nil, false
		}
	}

	return func() {
		if s.rdb != nil {
			val, err := s.rdb.Get(context.Background(), RunLockKey).Result()
			if err == nil && val == runID {
				_ = s.rdb.Del(context.Background(), RunLockKey).Err()
			}
		}
		s.activeRunMu.Lock()
		if s.activeRunID == runID {
			s.activeRunID = ""
		}
		s.activeRunMu.Unlock()
	}, true
}

func (s *Service) isLockHeld(ctx context.Context) bool {
	s.activeRunMu.Lock()
	localActive := s.activeRunID != ""
	s.activeRunMu.Unlock()
	if localActive {
		return true
	}
	if s.rdb != nil {
		n, err := s.rdb.Exists(ctx, RunLockKey).Result()
		if err == nil && n > 0 {
			return true
		}
	}
	return false
}

func (s *Service) requestCancel(ctx context.Context, runID string) {
	s.cancelMu.Lock()
	s.cancelledRuns[runID] = struct{}{}
	s.cancelMu.Unlock()

	if s.rdb != nil {
		_ = s.rdb.Set(ctx, RunCancelKeyPrefix+runID, "1", 2*time.Hour).Err()
	}
	if !s.isLockHeld(ctx) {
		now := time.Now()
		_ = s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
			Where("run_id = ? AND status IN ?", runID, []string{StatusQueued, StatusGenerating, StatusScoring}).
			Updates(map[string]any{
				"status":        StatusCancelled,
				"error_message": "管理员已手动取消评测批次",
				"finished_at":   now,
			}).Error
	}
}

func (s *Service) isCancelled(ctx context.Context, runID string) bool {
	s.cancelMu.Lock()
	_, local := s.cancelledRuns[runID]
	s.cancelMu.Unlock()
	if local {
		return true
	}
	if s.rdb != nil {
		n, err := s.rdb.Exists(ctx, RunCancelKeyPrefix+runID).Result()
		if err == nil && n > 0 {
			return true
		}
	}
	return false
}

func (s *Service) clearCancelFlag(ctx context.Context, runID string) {
	s.cancelMu.Lock()
	delete(s.cancelledRuns, runID)
	s.cancelMu.Unlock()
	if s.rdb != nil {
		_ = s.rdb.Del(ctx, RunCancelKeyPrefix+runID).Err()
	}
}

// RecoverOrphanRuns 回收异常退出后无任何实例持有执行锁的僵尸运行态批次。
func (s *Service) RecoverOrphanRuns(ctx context.Context, staleAge time.Duration) (int, error) {
	if !s.cfg.Enabled || s.isLockHeld(ctx) {
		return 0, nil
	}
	q := s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("status IN ?", []string{StatusQueued, StatusGenerating, StatusScoring})
	if staleAge > 0 {
		q = q.Where("created_at < ?", time.Now().Add(-staleAge))
	}
	now := time.Now()
	res := q.Updates(map[string]any{
		"status":        StatusFailed,
		"error_message": "服务重启或执行中断导致评测批次异常终止，请重新发起",
		"finished_at":   now,
	})
	if res.Error != nil {
		return 0, res.Error
	}
	if res.RowsAffected > 0 {
		logger.L().Warn("已回收孤儿 RAG 评测批次", zap.Int64("count", res.RowsAffected))
	}
	return int(res.RowsAffected), nil
}

// ScheduleHandlers 返回 RAG 评测模块供动态定时任务系统统一注册的内置脚本。
func (s *Service) ScheduleHandlers() []port.ScheduleHandler {
	return []port.ScheduleHandler{
		&traceCleanupScheduleHandler{svc: s},
		&orphanRecoverScheduleHandler{svc: s},
	}
}

type traceCleanupScheduleHandler struct {
	svc *Service
}

func (h *traceCleanupScheduleHandler) ScriptCode() string  { return "rag_eval_trace_cleanup" }
func (h *traceCleanupScheduleHandler) DisplayName() string { return "线上 RAG Trace 快照清理" }
func (h *traceCleanupScheduleHandler) DefaultCron() string { return "0 * * * *" }
func (h *traceCleanupScheduleHandler) DefaultDescription() string {
	return "清理超过保留期的线上问答 Trace 快照"
}

func (h *traceCleanupScheduleHandler) Execute(ctx context.Context) (string, error) {
	n, err := h.svc.PurgeExpiredTraces(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("deleted=%d", n), nil
}

type orphanRecoverScheduleHandler struct {
	svc *Service
}

func (h *orphanRecoverScheduleHandler) ScriptCode() string  { return "rag_eval_orphan_recover" }
func (h *orphanRecoverScheduleHandler) DisplayName() string { return "RAG 评测孤儿任务回收" }
func (h *orphanRecoverScheduleHandler) DefaultCron() string { return "* * * * *" }
func (h *orphanRecoverScheduleHandler) DefaultDescription() string {
	return "回收多实例异常退出后残留的孤儿评测运行批次"
}

func (h *orphanRecoverScheduleHandler) Execute(ctx context.Context) (string, error) {
	n, err := h.svc.RecoverOrphanRuns(ctx, 2*time.Minute)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("recovered=%d", n), nil
}
