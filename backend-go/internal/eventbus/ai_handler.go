package eventbus

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

const agentLockPrefix = "im:agent:lock:"

var (
	errConversationLocked = errors.New("conversation agent lock busy")
	unlockLuaScript       = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
else
	return 0
end
`)
)

type aiRequestFields struct {
	ConversationID string
	UserMessageID  string
	GenerationID   string
}

func parseAIReplyRequestPayload(payloadJSON string) (*aiRequestFields, bool) {
	var stored struct {
		Event struct {
			ConversationID string `json:"conversation_id"`
			Payload        struct {
				UserMessageID string `json:"user_message_id"`
				GenerationID  string `json:"generation_id"`
			} `json:"payload"`
		} `json:"event"`
	}
	if json.Unmarshal([]byte(payloadJSON), &stored) != nil {
		return nil, false
	}
	f := &aiRequestFields{
		ConversationID: strings.TrimSpace(stored.Event.ConversationID),
		UserMessageID:  strings.TrimSpace(stored.Event.Payload.UserMessageID),
		GenerationID:   strings.TrimSpace(stored.Event.Payload.GenerationID),
	}
	if !imservice.IsValidID(f.ConversationID) || !imservice.IsValidID(f.UserMessageID) || !imservice.IsValidID(f.GenerationID) {
		return nil, false
	}
	return f, true
}

func (b *Bus) replyTimeoutDuration() time.Duration {
	sec := 60
	if b.cfg != nil && b.cfg.IM.ReplyTimeoutSeconds > 0 {
		sec = b.cfg.IM.ReplyTimeoutSeconds
	}
	return time.Duration(sec) * time.Second
}

func (b *Bus) historyLimit() int {
	if b.cfg != nil && b.cfg.IM.HistoryLimit > 0 {
		return b.cfg.IM.HistoryLimit
	}
	return 20
}

func (b *Bus) acquireConversationLock(ctx context.Context, convID string) (string, bool) {
	if b.rdb == nil {
		return "no-redis", true
	}
	token := ids.NewID()
	lease := b.outboxLeaseDuration(ws.EventAIReplyRequested)
	ok, err := b.rdb.SetNX(ctx, agentLockPrefix+convID, token, lease).Result()
	if err != nil || !ok {
		return "", false
	}
	return token, true
}

func (b *Bus) releaseConversationLock(convID, token string) {
	if b.rdb == nil || token == "" || token == "no-redis" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = unlockLuaScript.Run(ctx, b.rdb, []string{agentLockPrefix + convID}, token).Result()
}

// handleAIReplyRequested 处理 ai.reply.requested 事件：
// 1. 获取会话级分布式锁 im:agent:lock:{convId}；
// 2. 校验小会话仍处于 OPEN & AI_AGENT 且 current_generation_id 匹配；
// 3. 优先经过 port.FAQPort 匹配（DirectHit 时直接落库 FAQ 回复 + Outbox + EvalTrace）；
// 4. 未直中时创建 RUNNING AgentTask，拉取历史、签名附件链接、FAQ 桥接候选与生效提示词，流式调用 AiEnginePort.StreamAgentReply；
// 5. StreamDelta 实时推送 ai.message.delta 给客户；
// 6. FinalReplyResult / FallbackHandoff 在单事务内分配 next_seq、落库 AI im_message + im_outbox (message.created + ai.message.finish) + 更新 agent_task + 记录 EvalTrace。
func (b *Bus) handleAIReplyRequested(ctx context.Context, env kafkaOutboxEnvelope) error {
	fields, ok := parseAIReplyRequestPayload(env.PayloadJSON)
	if !ok {
		return nil
	}

	// 幂等检查：该 generation_id 是否已生成过 AI 消息
	if b.generationAlreadyPersisted(ctx, fields.GenerationID) {
		return nil
	}

	// 1. 获取每大会话 Redis 互斥锁 im:agent:lock:{convId}
	lockToken, locked := b.acquireConversationLock(ctx, fields.ConversationID)
	if !locked {
		// 若该轮次已被更新的消息或转人工取代，则直接结束无需重试；否则交由 Outbox 稍后重试
		if _, alive := b.loadAliveAgentSession(ctx, fields.ConversationID, fields.GenerationID); !alive {
			return nil
		}
		return errConversationLocked
	}
	defer b.releaseConversationLock(fields.ConversationID, lockToken)

	// 2. 抢锁后二次校验幂等与会话存活
	if b.generationAlreadyPersisted(ctx, fields.GenerationID) {
		return nil
	}
	sess, alive := b.loadAliveAgentSession(ctx, fields.ConversationID, fields.GenerationID)
	if !alive || sess == nil {
		return nil
	}

	var userMsg model.IMMessage
	if err := b.db.WithContext(ctx).Where("message_id = ?", fields.UserMessageID).First(&userMsg).Error; err != nil {
		return nil
	}
	userWire := imservice.ParseMessageWire(userMsg)
	userQuestion := strings.TrimSpace(userWire.Content)
	started := time.Now()

	rt, faqPort, aiEngine, promptReader, evalRecorder, _ := b.getDeps()

	// 3. 优先咨询 Go 进程内 FAQPort（纯文本消息）
	var bridgeCandidates []*aiv1.FaqBridgeCandidate
	if faqPort != nil && userMsg.MessageType == imservice.MsgTypeText && len(userWire.Attachments) == 0 && userQuestion != "" {
		decision, err := faqPort.MatchQuestion(ctx, fields.ConversationID, sess.CustomerID, userQuestion, "")
		if err == nil && decision != nil {
			if decision.DirectHit && decision.MatchedFAQ != nil && strings.TrimSpace(decision.MatchedFAQ.AnswerShort) != "" {
				return b.persistDirectFAQReply(ctx, *sess, userMsg, fields.GenerationID, decision, started, evalRecorder)
			}
			bridgeCandidates = decision.BridgeCandidates
		}
	}

	// 4. 创建 RUNNING 状态的 AgentTask
	now := time.Now()
	agentTask := model.AgentTask{
		TaskID:          ids.NewID(),
		ConversationID:  sess.ConversationID,
		SessionID:       sess.SessionID,
		CustomerID:      sess.CustomerID,
		GenerationID:    fields.GenerationID,
		SourceMessageID: userMsg.MessageID,
		Status:          "RUNNING",
		UserVisible:     0,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := b.db.WithContext(ctx).Create(&agentTask).Error; err != nil {
		return err
	}

	// 5. 构建 AgentReplyRequest（历史对话、当前附件签名链接、FAQ 候选、生效提示词）
	historyProto, currentAttsProto := b.buildHistoryAndAttachments(ctx, sess.ConversationID, sess.SessionID, userMsg.Seq, userMsg.MessageID)

	var sysPrompts, promptRevs map[string]string
	if promptReader != nil {
		if contents, revs, err := promptReader.ActivePrompts(ctx); err == nil {
			sysPrompts = contents
			promptRevs = revs
		}
	}

	req := &aiv1.AgentReplyRequest{
		ConversationId:     sess.ConversationID,
		SessionId:          sess.SessionID,
		CustomerId:         sess.CustomerID,
		UserMessageId:      userMsg.MessageID,
		GenerationId:       fields.GenerationID,
		AgentTaskId:        agentTask.TaskID,
		UserQuestion:       userQuestion,
		History:            historyProto,
		CurrentAttachments: currentAttsProto,
		FaqCandidates:      bridgeCandidates,
		SystemPrompts:      sysPrompts,
		PromptRevisions:    promptRevs,
		ChannelMode:        "DUAL_CHANNEL",
	}

	var finalRes *aiv1.FinalReplyResult
	var fallbackRes *aiv1.FallbackHandoff
	var lastDeltaText string
	var chunkCounter atomic.Int32

	replyCtx, cancel := context.WithTimeout(ctx, b.replyTimeoutDuration())
	defer cancel()

	var streamErr error
	if aiEngine != nil {
		streamErr = aiEngine.StreamAgentReply(replyCtx, req, func(ev *aiv1.AgentReplyEvent) error {
			if ev == nil {
				return nil
			}
			if delta := ev.GetDelta(); delta != nil {
				if _, stillAlive := b.loadAliveAgentSession(replyCtx, fields.ConversationID, fields.GenerationID); !stillAlive {
					return context.Canceled
				}
				seqNo := delta.GetChunkSeq()
				if seqNo <= 0 {
					seqNo = chunkCounter.Add(1)
				} else {
					chunkCounter.Store(seqNo)
				}
				cleanText := imservice.WithoutCitations(delta.GetCumulativeText(), true)
				reasoning := strings.TrimSpace(delta.GetCumulativeReasoning())
				if cleanText != "" {
					lastDeltaText = cleanText
				}
				if (cleanText != "" || reasoning != "") && rt != nil {
					frame := ws.BuildAIMessageDelta(sess.ConversationID, fields.GenerationID, seqNo, reasoning, cleanText).Marshal()
					_ = rt.PushToCustomer(replyCtx, sess.CustomerID, frame)
				}
				return nil
			}
			if fin := ev.GetFinal(); fin != nil {
				finalRes = fin
				return nil
			}
			if fb := ev.GetFallback(); fb != nil {
				fallbackRes = fb
				return nil
			}
			return nil
		})
	} else {
		// 本地无 AI 引擎连接时的安全回退响应
		finalRes = &aiv1.FinalReplyResult{
			Content:       "已收到。我可以继续记录您的问题；需要专人处理时请转人工，这段对话会一起交给坐席。",
			AiReplyStatus: "GENERATED",
		}
	}

	// 若中途客户转人工或被新消息抢占导致轮次不再存活，将 AgentTask 标为 ABANDONED 并安全退出
	if _, stillAlive := b.loadAliveAgentSession(ctx, fields.ConversationID, fields.GenerationID); !stillAlive {
		finNow := time.Now()
		_ = b.db.WithContext(ctx).Model(&model.AgentTask{}).Where("task_id = ?", agentTask.TaskID).Updates(map[string]any{
			"status":      "ABANDONED",
			"updated_at":  finNow,
			"finished_at": finNow,
		}).Error
		return nil
	}

	// 若流式调用出错且未收到 Final / Fallback，构造标准兜底 FallbackHandoff
	if finalRes == nil && fallbackRes == nil {
		errCode := "MODEL_ERROR"
		errMsg := "系统暂时繁忙，请稍后重试，或点击下方按钮转接人工客服。"
		if errors.Is(streamErr, context.DeadlineExceeded) || errors.Is(replyCtx.Err(), context.DeadlineExceeded) {
			errCode = "MODEL_TIMEOUT"
			errMsg = "回复超时，请稍后重试，或点击下方按钮转接人工客服。"
		} else if lastDeltaText != "" && streamErr == nil {
			finalRes = &aiv1.FinalReplyResult{
				Content:       lastDeltaText,
				AiReplyStatus: "GENERATED",
			}
		}
		if finalRes == nil {
			fallbackRes = &aiv1.FallbackHandoff{
				Message:   errMsg,
				ErrorCode: errCode,
				Card: &aiv1.CardPayload{
					Type:        "human_handoff",
					Title:       "转接人工客服",
					Description: "您可以点击下方按钮转接人工客服，由人工坐席为您继续处理。",
					ActionText:  "转接人工客服",
				},
			}
		}
	}

	return b.persistAgentOutcome(ctx, *sess, userMsg, agentTask.TaskID, fields.GenerationID, userQuestion, promptRevs, finalRes, fallbackRes, started, evalRecorder)
}

func (b *Bus) persistDirectFAQReply(
	ctx context.Context,
	sess model.IMSession,
	userMsg model.IMMessage,
	generationID string,
	decision *port.FAQMatchDecision,
	started time.Time,
	evalRecorder port.EvalTraceRecorder,
) error {
	faq := decision.MatchedFAQ
	var sources []ws.SourceWire
	if strings.TrimSpace(faq.SourceURL) != "" {
		title := strings.TrimSpace(faq.SourceArticle)
		if title == "" {
			title = faq.Question
		}
		sources = append(sources, ws.SourceWire{
			Title: title,
			URL:   strings.TrimSpace(faq.SourceURL),
		})
	}

	var aiMsgID string
	var outboxIDs []string
	elapsedMs := time.Since(started).Milliseconds()

	err := b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var conv model.IMConversation
		if err := imservice.LockForUpdate(tx).Where("conversation_id = ?", sess.ConversationID).First(&conv).Error; err != nil {
			return err
		}
		var lockedSess model.IMSession
		if err := imservice.LockForUpdate(tx).Where("session_id = ?", sess.SessionID).First(&lockedSess).Error; err != nil {
			return err
		}
		if !isAgentSessionTurnValid(&lockedSess, generationID) {
			return nil
		}
		var dup model.IMMessage
		if err := tx.Where("source_generation_id = ?", generationID).First(&dup).Error; err == nil {
			return nil
		}

		seq := conv.NextSeq
		conv.NextSeq = seq + 1
		now := time.Now()
		conv.UpdatedAt = now
		lockedSess.UpdatedAt = now
		lockedSess.CurrentGenerationID = nil

		contentJSON := imservice.EncodeContentJSON(imservice.ContentPayloadOptions{
			Text:    faq.AnswerShort,
			FAQID:   faq.FAQID,
			Detail:  faq.AnswerDetail,
			Sources: sources,
		})
		genCopy := generationID
		replyToCopy := userMsg.MessageID
		aiMsg := model.IMMessage{
			MessageID:          ids.NewID(),
			ConversationID:     conv.ConversationID,
			SessionID:          lockedSess.SessionID,
			Seq:                seq,
			SenderType:         imservice.SenderAI,
			SenderID:           imservice.AISenderID,
			SourceGenerationID: &genCopy,
			MessageType:        imservice.MsgTypeText,
			ContentJSON:        contentJSON,
			ReplyToMessageID:   &replyToCopy,
			CreatedAt:          now,
		}
		if err := tx.Create(&aiMsg).Error; err != nil {
			return err
		}
		aiMsgID = aiMsg.MessageID
		wire := imservice.ParseMessageWire(aiMsg)

		msgEvID, err := insertOutboxRowTx(tx, ws.EventMessageCreated, conv.ConversationID,
			ws.BuildOutboxPayload(ws.AudienceCustomer, conv.CustomerID, "", &seq, "", ws.BuildMessageCreated(wire)), now)
		if err != nil {
			return err
		}
		finEvID, err := insertOutboxRowTx(tx, ws.EventAIMessageFinish, conv.ConversationID,
			ws.BuildOutboxPayload(ws.AudienceCustomer, conv.CustomerID, "", nil, "",
				ws.BuildAIMessageFinish(conv.ConversationID, generationID, aiMsg.MessageID, seq)), now)
		if err != nil {
			return err
		}
		outboxIDs = append(outboxIDs, msgEvID, finEvID)

		if err := tx.Model(&model.IMSession{}).Where("id = ?", lockedSess.ID).Updates(map[string]any{
			"current_generation_id": nil,
			"updated_at":            now,
		}).Error; err != nil {
			return err
		}
		return tx.Model(&model.IMConversation{}).Where("id = ?", conv.ID).Updates(map[string]any{
			"next_seq":   conv.NextSeq,
			"updated_at": now,
		}).Error
	})
	if err != nil {
		return err
	}

	b.Notify(outboxIDs...)

	if aiMsgID != "" && evalRecorder != nil {
		matchType := decision.MatchType
		if matchType == "" {
			matchType = "DIRECT"
		}
		_ = evalRecorder.RecordTrace(ctx, port.EvalTraceInput{
			ConversationID: sess.ConversationID,
			SessionID:      sess.SessionID,
			UserMessageID:  userMsg.MessageID,
			AIMessageID:    aiMsgID,
			UserQuestion:   imservice.PlainTextFromContentJSON(userMsg.ContentJSON),
			Channel:        "FAQ_DIRECT",
			MatchedFAQID:   faq.FAQID,
			FAQMatchType:   matchType,
			FAQBridged:     false,
			AnswerText:     faq.AnswerShort,
			AnswerStatus:   "FAQ",
			ElapsedMs:      elapsedMs,
		})
	}
	return nil
}

func (b *Bus) persistAgentOutcome(
	ctx context.Context,
	sess model.IMSession,
	userMsg model.IMMessage,
	agentTaskID, generationID, userQuestion string,
	promptRevs map[string]string,
	finalRes *aiv1.FinalReplyResult,
	fallbackRes *aiv1.FallbackHandoff,
	started time.Time,
	evalRecorder port.EvalTraceRecorder,
) error {
	var contentText, detailText, aiStatus string
	var sources []ws.SourceWire
	var usedSourceIDs []string
	var cardWire *ws.CardWire
	var protoTrace *aiv1.TraceSnapshot
	taskStatus := "SUCCEEDED"
	var userVisible int8 = 1

	if finalRes != nil {
		contentText = strings.TrimSpace(imservice.WithoutCitations(finalRes.GetContent(), false))
		detailText = strings.TrimSpace(finalRes.GetDetail())
		aiStatus = strings.TrimSpace(finalRes.GetAiReplyStatus())
		if aiStatus == "" {
			aiStatus = "GENERATED"
		}
		for _, src := range finalRes.GetSources() {
			if src == nil {
				continue
			}
			if docID := strings.TrimSpace(src.GetDocId()); docID != "" {
				usedSourceIDs = append(usedSourceIDs, docID)
			}
			if u := strings.TrimSpace(src.GetUrl()); u != "" {
				sources = append(sources, ws.SourceWire{
					Title: src.GetTitle(),
					URL:   u,
				})
			}
		}
		cardWire = protoCardToWire(finalRes.GetCard())
		protoTrace = finalRes.GetTrace()
	} else if fallbackRes != nil {
		taskStatus = "FAILED"
		contentText = strings.TrimSpace(imservice.WithoutCitations(fallbackRes.GetMessage(), false))
		if contentText == "" {
			contentText = "系统暂时繁忙，请稍后重试，或转接人工客服。"
		}
		aiStatus = strings.TrimSpace(fallbackRes.GetErrorCode())
		if aiStatus == "" {
			aiStatus = "MODEL_ERROR"
		}
		cardWire = protoCardToWire(fallbackRes.GetCard())
		protoTrace = fallbackRes.GetTrace()
	}

	if contentText == "" && cardWire == nil {
		contentText = "抱歉，暂时无法回答该问题，您可以尝试补充描述或转接人工客服。"
	}

	msgType := imservice.MsgTypeText
	if cardWire != nil {
		msgType = imservice.MsgTypeCard
	}
	elapsedMs := time.Since(started).Milliseconds()

	var aiMsgID string
	var outboxIDs []string

	err := b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var conv model.IMConversation
		if err := imservice.LockForUpdate(tx).Where("conversation_id = ?", sess.ConversationID).First(&conv).Error; err != nil {
			return err
		}
		var lockedSess model.IMSession
		if err := imservice.LockForUpdate(tx).Where("session_id = ?", sess.SessionID).First(&lockedSess).Error; err != nil {
			return err
		}
		now := time.Now()

		if !isAgentSessionTurnValid(&lockedSess, generationID) {
			return tx.Model(&model.AgentTask{}).Where("task_id = ?", agentTaskID).Updates(map[string]any{
				"status":      "ABANDONED",
				"updated_at":  now,
				"finished_at": now,
			}).Error
		}
		var dup model.IMMessage
		if err := tx.Where("source_generation_id = ?", generationID).First(&dup).Error; err == nil {
			return nil
		}

		seq := conv.NextSeq
		conv.NextSeq = seq + 1
		conv.UpdatedAt = now
		lockedSess.UpdatedAt = now
		lockedSess.CurrentGenerationID = nil

		if protoTrace != nil && len(usedSourceIDs) == 0 && len(protoTrace.GetUsedSourceIds()) > 0 {
			usedSourceIDs = protoTrace.GetUsedSourceIds()
		}

		contentJSON := imservice.EncodeContentJSON(imservice.ContentPayloadOptions{
			Text:          contentText,
			Detail:        detailText,
			Sources:       sources,
			Card:          cardWire,
			AIReplyStatus: aiStatus,
			ElapsedMs:     elapsedMs,
			UsedSourceIDs: usedSourceIDs,
		})

		genCopy := generationID
		replyToCopy := userMsg.MessageID
		aiMsg := model.IMMessage{
			MessageID:          ids.NewID(),
			ConversationID:     conv.ConversationID,
			SessionID:          lockedSess.SessionID,
			Seq:                seq,
			SenderType:         imservice.SenderAI,
			SenderID:           imservice.AISenderID,
			SourceGenerationID: &genCopy,
			MessageType:        msgType,
			ContentJSON:        contentJSON,
			ReplyToMessageID:   &replyToCopy,
			CreatedAt:          now,
		}
		if err := tx.Create(&aiMsg).Error; err != nil {
			return err
		}
		aiMsgID = aiMsg.MessageID
		wire := imservice.ParseMessageWire(aiMsg)

		msgEvID, err := insertOutboxRowTx(tx, ws.EventMessageCreated, conv.ConversationID,
			ws.BuildOutboxPayload(ws.AudienceCustomer, conv.CustomerID, "", &seq, "", ws.BuildMessageCreated(wire)), now)
		if err != nil {
			return err
		}
		finEvID, err := insertOutboxRowTx(tx, ws.EventAIMessageFinish, conv.ConversationID,
			ws.BuildOutboxPayload(ws.AudienceCustomer, conv.CustomerID, "", nil, "",
				ws.BuildAIMessageFinish(conv.ConversationID, generationID, aiMsg.MessageID, seq)), now)
		if err != nil {
			return err
		}
		outboxIDs = append(outboxIDs, msgEvID, finEvID)

		if err := tx.Model(&model.AgentTask{}).Where("task_id = ?", agentTaskID).Updates(map[string]any{
			"status":       taskStatus,
			"user_visible": userVisible,
			"updated_at":   now,
			"finished_at":  now,
		}).Error; err != nil {
			return err
		}

		if err := tx.Model(&model.IMSession{}).Where("id = ?", lockedSess.ID).Updates(map[string]any{
			"current_generation_id": nil,
			"updated_at":            now,
		}).Error; err != nil {
			return err
		}
		return tx.Model(&model.IMConversation{}).Where("id = ?", conv.ID).Updates(map[string]any{
			"next_seq":   conv.NextSeq,
			"updated_at": now,
		}).Error
	})
	if err != nil {
		return err
	}

	b.Notify(outboxIDs...)

	if aiMsgID != "" && evalRecorder != nil {
		channel := "RAG_DOC"
		answerStatus := aiStatus
		faqBridged := false
		if protoTrace != nil {
			if c := strings.TrimSpace(protoTrace.GetChannel()); c != "" {
				channel = c
			}
			if as := strings.TrimSpace(protoTrace.GetAnswerStatus()); as != "" {
				answerStatus = as
			}
			faqBridged = protoTrace.GetFaqBridged()
			if protoTrace.GetElapsedMs() > 0 {
				elapsedMs = protoTrace.GetElapsedMs()
			}
		} else if fallbackRes != nil {
			channel = "ERROR"
		}
		_ = evalRecorder.RecordTrace(ctx, port.EvalTraceInput{
			ConversationID:  sess.ConversationID,
			SessionID:       sess.SessionID,
			UserMessageID:   userMsg.MessageID,
			AIMessageID:     aiMsgID,
			UserQuestion:    userQuestion,
			Channel:         channel,
			FAQBridged:      faqBridged,
			AnswerText:      contentText,
			AnswerStatus:    answerStatus,
			PromptRevisions: promptRevs,
			ElapsedMs:       elapsedMs,
			ProtoTrace:      protoTrace,
		})
	}
	return nil
}

func (b *Bus) buildHistoryAndAttachments(
	ctx context.Context,
	convID, sessID string,
	untilSeq int64,
	currentMsgID string,
) ([]*aiv1.HistoryMessage, []*aiv1.AttachmentMeta) {
	var rows []model.IMMessage
	_ = b.db.WithContext(ctx).
		Where("conversation_id = ? AND session_id = ? AND seq <= ?", convID, sessID, untilSeq).
		Order("seq DESC").
		Limit(b.historyLimit()).
		Find(&rows).Error
	for l, r := 0, len(rows)-1; l < r; l, r = l+1, r-1 {
		rows[l], rows[r] = rows[r], rows[l]
	}

	// 批量查出涉及的附件 ObjectKey 以生成私有空间签名下载链接
	var allAttIDs []string
	wires := make([]ws.MessageWire, 0, len(rows))
	for _, r := range rows {
		w := imservice.ParseMessageWire(r)
		wires = append(wires, w)
		for _, att := range w.Attachments {
			if att.ID != "" {
				allAttIDs = append(allAttIDs, att.ID)
			}
		}
	}
	attKeyMap := make(map[string]string, len(allAttIDs))
	if len(allAttIDs) > 0 {
		var attRows []model.IMAttachment
		_ = b.db.WithContext(ctx).Where("attachment_id IN ?", allAttIDs).Find(&attRows).Error
		for _, a := range attRows {
			attKeyMap[a.AttachmentID] = a.ObjectKey
		}
	}

	history := make([]*aiv1.HistoryMessage, 0, len(wires))
	var currentAtts []*aiv1.AttachmentMeta

	for _, w := range wires {
		if w.MessageType == imservice.MsgTypeWelcome || w.MessageType == imservice.MsgTypeCard {
			continue
		}
		var protoAtts []*aiv1.AttachmentMeta
		for _, a := range w.Attachments {
			signedURL := ""
			if objKey := attKeyMap[a.ID]; objKey != "" && b.signer != nil {
				signedURL = b.signer.PrivateDownloadURL(objKey, 2*time.Hour)
			}
			meta := &aiv1.AttachmentMeta{
				AttachmentId: a.ID,
				Name:         a.Name,
				Mime:         a.Mime,
				Size:         a.Size,
				SignedUrl:    signedURL,
			}
			protoAtts = append(protoAtts, meta)
			if w.MessageID == currentMsgID {
				currentAtts = append(currentAtts, meta)
			}
		}
		history = append(history, &aiv1.HistoryMessage{
			MessageId:   w.MessageID,
			Seq:         w.Seq,
			SenderType:  w.SenderType,
			MessageType: w.MessageType,
			Content:     w.Content,
			Attachments: protoAtts,
			CreatedAtMs: w.ServerTime,
		})
	}
	return history, currentAtts
}

func (b *Bus) generationAlreadyPersisted(ctx context.Context, generationID string) bool {
	var existing model.IMMessage
	return b.db.WithContext(ctx).Where("source_generation_id = ?", generationID).First(&existing).Error == nil
}

func (b *Bus) loadAliveAgentSession(ctx context.Context, convID, generationID string) (*model.IMSession, bool) {
	now := time.Now()
	// 若已有排队或人工接待中的 HUMAN 会话接管，则 AI 助手轮次立即失效
	var humanCnt int64
	_ = b.db.WithContext(ctx).Model(&model.IMSession{}).
		Where("conversation_id = ? AND session_kind = ? AND status = ? AND expires_at > ? AND mode IN ?",
			convID, imservice.KindHuman, imservice.StatusOpen, now, []string{imservice.ModeQueueing, imservice.ModeHumanAgent}).
		Count(&humanCnt).Error
	if humanCnt > 0 {
		return nil, false
	}

	var sess model.IMSession
	err := b.db.WithContext(ctx).
		Where("conversation_id = ? AND session_kind = ? AND current_generation_id = ?", convID, imservice.KindAgent, generationID).
		First(&sess).Error
	if err != nil {
		return nil, false
	}
	if !isAgentSessionTurnValid(&sess, generationID) {
		return nil, false
	}
	return &sess, true
}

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
