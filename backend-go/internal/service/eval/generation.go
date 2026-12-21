package eval

import (
	"context"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
)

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

type generationConfig struct {
	channelMode        string
	includeFAQBridge   bool
	prompts, revisions map[string]string
}

func (s *Service) executeSingleCase(ctx context.Context, question, previousQuestion string, cfg generationConfig) caseExecutionResult {
	channelMode, includeFAQBridge := cfg.channelMode, cfg.includeFAQBridge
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
					rewrittenQueries: []string{},
					actualChannel:    ChannelFAQDirect,
					matchedFAQID:     &faqID,
					faqBridged:       false,
					answerStatus:     "FAQ",
					answerText:       ans,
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
	if s.aiEngine == nil || ctx.Err() != nil {
		return caseExecutionResult{
			actualChannel: ChannelError,
			answerStatus:  "MODEL_ERROR",
			answerText:    "",
			rerankStatus:  "NOT_APPLICABLE",
			elapsedMs:     time.Since(start).Milliseconds(),
		}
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
		SystemPrompts:   cfg.prompts,
		PromptRevisions: cfg.revisions,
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
	if finalEvent == nil && fallbackEvent == nil && (streamErr != nil || lastDeltaText == "") {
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
