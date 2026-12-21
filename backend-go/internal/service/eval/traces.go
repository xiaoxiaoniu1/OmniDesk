package eval

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// RecordTrace 实现 port.EvalTraceRecorder，记录线上真实问答快照供可观测性与抽样评测使用。
func (s *Service) RecordTrace(ctx context.Context, record port.EvalTraceInput) error {
	if !s.cfg.Enabled || !s.cfg.TraceEnabled {
		return nil
	}
	q := strings.TrimSpace(record.UserQuestion)
	if q == "" {
		return nil
	}

	// 线上采集优先采用业务端确认的通道、状态与耗时，其余字段沿用离线解析规则。
	trace := extractFromTrace(record.AnswerText, "GENERATED", ChannelRAGDoc, nil, record.ProtoTrace, 0)
	channel := cmp.Or(strings.TrimSpace(record.Channel), trace.actualChannel)
	answerStatus := cmp.Or(strings.TrimSpace(record.AnswerStatus), trace.answerStatus)
	elapsedMs := record.ElapsedMs
	if elapsedMs <= 0 {
		elapsedMs = trace.elapsedMs
	}

	rewrittenBytes, _ := json.Marshal(nonNilSlice(trace.rewrittenQueries))
	contextsBytes, _ := json.Marshal(nonNilSlice(trace.contexts))
	usedBytes, _ := json.Marshal(nonNilSlice(trace.usedSourceIDs))
	revMap := record.PromptRevisions
	if revMap == nil {
		revMap = map[string]string{}
	}
	revBytes, _ := json.Marshal(revMap)

	row := model.RagEvalTrace{
		TraceID:               ids.NewID(),
		ConversationID:        clipEvalStr(record.ConversationID, 32),
		SessionID:             clipEvalStr(record.SessionID, 32),
		UserMessageID:         optionalStringPtr(record.UserMessageID, 32),
		AIMessageID:           optionalStringPtr(record.AIMessageID, 32),
		Channel:               clipEvalStr(channel, 32),
		MatchedFAQID:          optionalStringPtr(record.MatchedFAQID, 32),
		FAQMatchType:          clipEvalStr(record.FAQMatchType, 32),
		FAQBridged:            record.FAQBridged || trace.faqBridged,
		UserQuestion:          clipEvalStr(q, 2000),
		RewrittenQueriesJSON:  string(rewrittenBytes),
		Intent:                clipEvalStr(trace.intent, 32),
		RetrievalStrategy:     clipEvalStr(trace.retrievalStrategy, 32),
		AgentTraceJSON:        trace.agentTraceJSON,
		RetrievedContextsJSON: string(contextsBytes),
		UsedSourceIDsJSON:     string(usedBytes),
		AnswerText:            record.AnswerText,
		AnswerStatus:          clipEvalStr(answerStatus, 32),
		RerankStatus:          clipEvalStr(trace.rerankStatus, 32),
		PromptRevisionsJSON:   clipEvalStr(string(revBytes), 512),
		IndexSignature:        clipEvalStr(record.ProtoTrace.GetIndexSignature(), 128),
		ElapsedMs:             elapsedMs,
		RerankMs:              max(0, trace.rerankMs),
		Feedback:              "",
		CreatedAt:             time.Now(),
	}
	return s.db.WithContext(ctx).Create(&row).Error
}

// UpdateFeedbackByAIMessage 实现 port.EvalTraceRecorder，关联客户对 AI 消息的 UP/DOWN 评价。
func (s *Service) UpdateFeedbackByAIMessage(ctx context.Context, aiMessageID, feedback string) error {
	if !s.cfg.Enabled || !s.cfg.TraceEnabled {
		return nil
	}
	msgID := strings.TrimSpace(aiMessageID)
	fb := strings.ToUpper(strings.TrimSpace(feedback))
	if msgID == "" || (fb != "UP" && fb != "DOWN") {
		return nil
	}
	return s.db.WithContext(ctx).Model(&model.RagEvalTrace{}).
		Where("ai_message_id = ?", msgID).
		Update("feedback", fb).Error
}

// ListTraces 分页查询线上真实问答 Trace 快照。
func (s *Service) ListTraces(ctx context.Context, channel, feedback, answerStatus string, faqBridged *bool, keyword, startTimeRaw, endTimeRaw string, page, size int) (*PageResponse[TraceResponse], error) {
	q, err := s.traceQuery(ctx, channel, feedback, answerStatus, faqBridged, startTimeRaw, endTimeRaw)
	if err != nil {
		return nil, err
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(user_question LIKE ? OR answer_text LIKE ?)", like, like)
	}
	return readPage(q, page, size, 100, "created_at DESC, id DESC", toTraceResponse)
}

// PromoteTrace 将单条线上问答 Trace 一键沉淀为回归评测用例。
func (s *Service) PromoteTrace(ctx context.Context, traceID string, req PromoteTraceRequest) (*CaseResponse, error) {
	var trace model.RagEvalTrace
	if err := s.db.WithContext(ctx).Where("trace_id = ?", strings.TrimSpace(traceID)).First(&trace).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("线上追踪记录不存在")
		}
		return nil, err
	}
	shortID := trace.TraceID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	matchedFAQ := ""
	if trace.MatchedFAQID != nil {
		matchedFAQ = *trace.MatchedFAQID
	}
	answerCheck := strings.TrimSpace(req.AnswerCheck)
	if answerCheck == "" {
		answerCheck = "来源线上真实问答 Trace 沉淀"
	}
	enabled := true
	return s.CreateCase(ctx, req.DatasetID, CaseSaveRequest{
		ExternalID:       "trace-" + shortID,
		Question:         clipEvalStr(trace.UserQuestion, 2000),
		PreviousQuestion: "",
		ExpectedChannel:  nonEmptyStr(req.ExpectedChannel, "ANY"),
		ExpectedBehavior: nonEmptyStr(req.ExpectedBehavior, "ANSWER"),
		ExpectedFAQID:    matchedFAQ,
		GoldenDocID:      "",
		Evidence:         []string{},
		ReferenceAnswer:  req.ReferenceAnswer,
		AnswerCheck:      answerCheck,
		Enabled:          &enabled,
	})
}

// PurgeExpiredTraces 按保留期分批清理过期线上 Trace（兼容 MySQL 与 SQLite）。
func (s *Service) PurgeExpiredTraces(ctx context.Context) (int, error) {
	if !s.cfg.Enabled || !s.cfg.TraceEnabled || s.cfg.TraceRetentionDays <= 0 {
		return 0, nil
	}
	const batchSize = 500
	cutoff := time.Now().AddDate(0, 0, -s.cfg.TraceRetentionDays)
	totalDeleted := 0
	for {
		var batchIDs []int64
		if err := s.db.WithContext(ctx).Model(&model.RagEvalTrace{}).
			Where("created_at < ?", cutoff).
			Order("id ASC").
			Limit(batchSize).
			Pluck("id", &batchIDs).Error; err != nil {
			return totalDeleted, err
		}
		if len(batchIDs) == 0 {
			break
		}
		res := s.db.WithContext(ctx).Where("id IN ?", batchIDs).Delete(&model.RagEvalTrace{})
		if res.Error != nil {
			return totalDeleted, res.Error
		}
		deleted := int(res.RowsAffected)
		totalDeleted += deleted
		if deleted < batchSize {
			break
		}
	}
	if totalDeleted > 0 {
		logger.L().Info("线上 RAG Trace 过期清理完成", zap.Int("deleted", totalDeleted))
	}
	return totalDeleted, nil
}

func toTraceResponse(t *model.RagEvalTrace) TraceResponse {
	return TraceResponse{
		TraceID:           t.TraceID,
		ConversationID:    t.ConversationID,
		SessionID:         t.SessionID,
		UserMessageID:     t.UserMessageID,
		AIMessageID:       t.AIMessageID,
		Channel:           t.Channel,
		MatchedFAQID:      t.MatchedFAQID,
		FAQMatchType:      t.FAQMatchType,
		FAQBridged:        t.FAQBridged,
		UserQuestion:      t.UserQuestion,
		RewrittenQueries:  parseStringSlice(t.RewrittenQueriesJSON),
		Intent:            t.Intent,
		RetrievalStrategy: t.RetrievalStrategy,
		AgentTrace:        parseJSONObjectList(t.AgentTraceJSON),
		RetrievedContexts: parseContextSnippets(t.RetrievedContextsJSON, nil),
		UsedSourceIDs:     parseStringSlice(t.UsedSourceIDsJSON),
		AnswerText:        t.AnswerText,
		AnswerStatus:      t.AnswerStatus,
		RerankStatus:      t.RerankStatus,
		PromptRevisions:   parseJSONObject(t.PromptRevisionsJSON),
		IndexSignature:    t.IndexSignature,
		ElapsedMs:         t.ElapsedMs,
		RerankMs:          t.RerankMs,
		Feedback:          t.Feedback,
		CreatedAt:         t.CreatedAt,
	}
}
