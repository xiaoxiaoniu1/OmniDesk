package eval

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
)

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
