package eventbus

import (
	"context"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

func isAgentSessionTurnValid(sess *model.IMSession, generationID string) bool {
	if sess == nil {
		return false
	}
	return sess.Status == imservice.StatusOpen &&
		sess.SessionKind == imservice.KindAgent &&
		sess.Mode == imservice.ModeAIAgent &&
		sess.ExpiresAt.After(time.Now()) &&
		sess.CurrentGenerationID != nil &&
		*sess.CurrentGenerationID == generationID
}

func protoCardToWire(c *aiv1.CardPayload) *ws.CardWire {
	if c == nil {
		return nil
	}
	items := make([]ws.CardItemWire, 0, len(c.GetItems()))
	for _, it := range c.GetItems() {
		if it == nil {
			continue
		}
		items = append(items, ws.CardItemWire{
			FAQID:    it.GetFaqId(),
			Question: it.GetQuestion(),
			Product:  it.GetProduct(),
		})
	}
	wos := make([]ws.WorkOrderCardItemWire, 0, len(c.GetWorkOrders()))
	for _, wo := range c.GetWorkOrders() {
		if wo == nil {
			continue
		}
		wos = append(wos, ws.WorkOrderCardItemWire{
			WorkOrderID:  wo.GetWorkOrderId(),
			TicketNo:     wo.GetTicketNo(),
			Domain:       wo.GetDomain(),
			SceneCode:    wo.GetSceneCode(),
			SceneName:    wo.GetSceneName(),
			Status:       wo.GetStatus(),
			TitleSummary: wo.GetTitleSummary(),
			Progress:     wo.GetProgress(),
			UpdatedAt:    wo.GetUpdatedAt(),
		})
	}
	return &ws.CardWire{
		Type:        imservice.NormalizeCardType(c.GetType()),
		Title:       c.GetTitle(),
		Description: c.GetDescription(),
		ActionText:  c.GetActionText(),
		Items:       items,
		WorkOrders:  wos,
	}
}

func insertOutboxRowTx(tx *gorm.DB, eventType, aggregateID, payloadJSON string, now time.Time) (string, error) {
	ev := model.IMOutbox{
		EventID:     ids.NewID(),
		AggregateID: aggregateID,
		EventType:   eventType,
		PayloadJSON: payloadJSON,
		Status:      "PENDING",
		Attempts:    0,
		NextRetryAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := tx.Create(&ev).Error; err != nil {
		return "", err
	}
	return ev.EventID, nil
}

// replyOutcome 在进入事务前完成文案、卡片、引用和评测字段的转换。
type replyOutcome struct {
	content    imservice.ContentPayloadOptions
	taskStatus string
	trace      port.EvalTraceInput
}

func faqReply(decision *port.FAQMatchDecision, elapsed int64) replyOutcome {
	faq := decision.MatchedFAQ
	content := imservice.ContentPayloadOptions{Text: faq.AnswerShort, Detail: faq.AnswerDetail, FAQID: faq.FAQID}
	if url := strings.TrimSpace(faq.SourceURL); url != "" {
		title := strings.TrimSpace(faq.SourceArticle)
		if title == "" {
			title = faq.Question
		}
		content.Sources = []ws.SourceWire{{Title: title, URL: url}}
	}
	match := decision.MatchType
	if match == "" {
		match = "DIRECT"
	}
	return replyOutcome{
		content: content,
		trace: port.EvalTraceInput{
			Channel:      "FAQ_DIRECT",
			MatchedFAQID: faq.FAQID,
			FAQMatchType: match,
			AnswerStatus: "FAQ",
			ElapsedMs:    elapsed,
		},
	}
}

func (s replyStream) reply(elapsed int64) replyOutcome {
	out := replyOutcome{taskStatus: "SUCCEEDED"}
	content := &out.content
	content.ElapsedMs = elapsed
	var trace *aiv1.TraceSnapshot
	if final := s.final; final != nil {
		content.Text = strings.TrimSpace(imservice.WithoutCitations(final.GetContent(), false))
		content.Detail = strings.TrimSpace(final.GetDetail())
		content.AIReplyStatus = strings.TrimSpace(final.GetAiReplyStatus())
		if content.AIReplyStatus == "" {
			content.AIReplyStatus = "GENERATED"
		}
		for _, src := range final.GetSources() {
			if id := strings.TrimSpace(src.GetDocId()); id != "" {
				content.UsedSourceIDs = append(content.UsedSourceIDs, id)
			}
			if url := strings.TrimSpace(src.GetUrl()); url != "" {
				content.Sources = append(content.Sources, ws.SourceWire{Title: src.GetTitle(), URL: url})
			}
		}
		content.Card = protoCardToWire(final.GetCard())
		trace = final.GetTrace()
	} else {
		out.taskStatus = "FAILED"
		content.Text = strings.TrimSpace(imservice.WithoutCitations(s.fallback.GetMessage(), false))
		if content.Text == "" {
			content.Text = "系统暂时繁忙，请稍后重试，或转接人工客服。"
		}
		content.AIReplyStatus = strings.TrimSpace(s.fallback.GetErrorCode())
		if content.AIReplyStatus == "" {
			content.AIReplyStatus = "MODEL_ERROR"
		}
		content.Card = protoCardToWire(s.fallback.GetCard())
		trace = s.fallback.GetTrace()
	}
	if content.Text == "" && content.Card == nil {
		content.Text = "抱歉，暂时无法回答该问题，您可以尝试补充描述或转接人工客服。"
	}
	if len(content.UsedSourceIDs) == 0 {
		content.UsedSourceIDs = trace.GetUsedSourceIds()
	}
	out.trace = port.EvalTraceInput{
		Channel:      strings.TrimSpace(trace.GetChannel()),
		AnswerStatus: strings.TrimSpace(trace.GetAnswerStatus()),
		FAQBridged:   trace.GetFaqBridged(),
		ElapsedMs:    elapsed,
		ProtoTrace:   trace,
	}
	if out.trace.Channel == "" {
		out.trace.Channel = "RAG_DOC"
		if trace == nil && s.fallback != nil {
			out.trace.Channel = "ERROR"
		}
	}
	if out.trace.AnswerStatus == "" {
		out.trace.AnswerStatus = content.AIReplyStatus
	}
	if trace.GetElapsedMs() > 0 {
		out.trace.ElapsedMs = trace.GetElapsedMs()
	}
	return out
}

func abandonTask(tx *gorm.DB, taskID string, now time.Time) error {
	if taskID == "" {
		return nil
	}
	return tx.Model(&model.AgentTask{}).Where("task_id = ? AND status = ?", taskID, "RUNNING").
		Updates(map[string]any{"status": "ABANDONED", "updated_at": now, "finished_at": now}).Error
}

// persistReply 将两条路径收敛到同一事务，提交成功后才能唤醒投递和写评测。
func (b *Bus) persistReply(ctx context.Context, lease *redislock.Lease, req *aiv1.AgentReplyRequest, out replyOutcome, recorder port.EvalTraceRecorder) error {
	if err := held(ctx, lease); err != nil {
		return err
	}
	msgType := imservice.MsgTypeText
	if out.content.Card != nil {
		msgType = imservice.MsgTypeCard
	}
	message := model.IMMessage{
		MessageID:          ids.NewID(),
		ConversationID:     req.ConversationId,
		SessionID:          req.SessionId,
		SenderType:         imservice.SenderAI,
		SenderID:           imservice.AISenderID,
		SourceGenerationID: &req.GenerationId,
		ReplyToMessageID:   &req.UserMessageId,
		MessageType:        msgType,
		ContentJSON:        imservice.EncodeContentJSON(out.content),
	}
	var events []string
	err := b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var conv model.IMConversation
		if err := imservice.LockForUpdate(tx).Where("conversation_id = ?", req.ConversationId).First(&conv).Error; err != nil {
			return err
		}
		var sess model.IMSession
		if err := imservice.LockForUpdate(tx).Where("session_id = ?", req.SessionId).First(&sess).Error; err != nil {
			return err
		}
		now := time.Now()
		if !isAgentSessionTurnValid(&sess, req.GenerationId) {
			return abandonTask(tx, req.AgentTaskId, now)
		}
		duplicate, err := generationPersisted(tx, req.GenerationId)
		if err != nil {
			return err
		}
		if duplicate {
			return abandonTask(tx, req.AgentTaskId, now)
		}
		message.Seq, message.CreatedAt = conv.NextSeq, now
		if err := tx.Create(&message).Error; err != nil {
			return err
		}
		events, err = insertReplyEvents(tx, conv.CustomerID, &message)
		if err != nil {
			return err
		}
		return finishTurn(tx, conv.ID, sess.ID, &message, req.AgentTaskId, out.taskStatus)
	})
	if err != nil || len(events) == 0 {
		return err
	}
	b.Notify(events...)
	if recorder != nil {
		trace := out.trace
		trace.ConversationID, trace.SessionID = req.ConversationId, req.SessionId
		trace.UserMessageID, trace.AIMessageID = req.UserMessageId, message.MessageID
		trace.UserQuestion, trace.AnswerText = req.UserQuestion, out.content.Text
		if req.AgentTaskId == "" && len(req.History) > 0 {
			trace.UserQuestion = req.History[len(req.History)-1].GetContent()
		}
		trace.PromptRevisions = req.PromptRevisions
		_ = recorder.RecordTrace(ctx, trace)
	}
	return nil
}

func insertReplyEvents(tx *gorm.DB, customerID string, msg *model.IMMessage) ([]string, error) {
	created := ws.BuildMessageCreated(imservice.ParseMessageWire(*msg))
	finish := ws.BuildAIMessageFinish(msg.ConversationID, *msg.SourceGenerationID, msg.MessageID, msg.Seq)
	add := func(event ws.EventEnvelope, seq *int64) (string, error) {
		payload := ws.BuildOutboxPayload(ws.AudienceCustomer, customerID, "", seq, "", event)
		return insertOutboxRowTx(tx, event.Type, msg.ConversationID, payload, msg.CreatedAt)
	}
	first, err := add(created, &msg.Seq)
	if err != nil {
		return nil, err
	}
	second, err := add(finish, nil)
	if err != nil {
		return nil, err
	}
	return []string{first, second}, nil
}

func finishTurn(tx *gorm.DB, convID, sessID int64, msg *model.IMMessage, taskID, status string) error {
	now := msg.CreatedAt
	if taskID != "" {
		err := tx.Model(&model.AgentTask{}).Where("task_id = ?", taskID).Updates(map[string]any{
			"status": status, "user_visible": 1, "updated_at": now, "finished_at": now,
		}).Error
		if err != nil {
			return err
		}
	}
	if err := tx.Model(&model.IMSession{}).Where("id = ?", sessID).Updates(map[string]any{
		"current_generation_id": nil, "updated_at": now,
	}).Error; err != nil {
		return err
	}
	return tx.Model(&model.IMConversation{}).Where("id = ?", convID).Updates(map[string]any{
		"next_seq": msg.Seq + 1, "updated_at": now,
	}).Error
}
