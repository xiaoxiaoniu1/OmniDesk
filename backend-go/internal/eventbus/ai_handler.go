package eventbus

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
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

const (
	agentLockPrefix = "im:agent:lock:"
	maxRelayDepth   = 5
)

var errConversationLocked = errors.New("conversation agent lock busy")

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

func (b *Bus) acquireConversationLease(ctx context.Context, convID string) (*redislock.Lease, bool) {
	leaseDur := b.outboxLeaseDuration(ws.EventAIReplyRequested)
	if leaseDur < 5*time.Second {
		leaseDur = 30 * time.Second
	}
	if b.locks == nil {
		return redislock.AcquireNoop(agentLockPrefix+convID, redislock.NewOwner()), true
	}
	lease, err := b.locks.Acquire(ctx, agentLockPrefix+convID, redislock.NewOwner(), redislock.Options{
		Lease:    leaseDur,
		Watchdog: true,
	})
	if err != nil {
		return nil, false
	}
	return lease, true
}

// handleAIReplyRequested 处理 ai.reply.requested 事件：
// 1. 获取带 Watchdog 自动续期的会话级分布式锁 im:agent:lock:{convId}；
// 2. 支持用户连续追问合并（自动聚合末尾连续未回复客户文本与图片/视频附件）；
// 3. 若流式生成期间用户继续补充新消息导致 GenerationID 被抢占，当前轮立即取消并标为 ABANDONED，
//    随后在持锁状态下原地零延迟接力（Relay，最多 5 层）执行最新 GenerationID，消除 Outbox 退避等待空窗。
func (b *Bus) handleAIReplyRequested(ctx context.Context, env kafkaOutboxEnvelope) error {
	initial, ok := parseAIReplyRequestPayload(env.PayloadJSON)
	if !ok {
		return nil
	}
	if b.generationAlreadyPersisted(ctx, initial.GenerationID) {
		return nil
	}

	// 1. 获取带 Watchdog 自动续期的每大会话 Redis 互斥锁
	lease, locked := b.acquireConversationLease(ctx, initial.ConversationID)
	if !locked {
		if _, alive := b.loadAliveAgentSession(ctx, initial.ConversationID, initial.GenerationID); !alive {
			return nil
		}
		return errConversationLocked
	}
	defer func() {
		_ = lease.Release(context.Background())
	}()

	// 2. 在同一把会话锁租约下执行当前轮次，若中途发生追问抢占则原地零延迟接力最新轮次
	cur := initial
	for depth := 0; depth <= maxRelayDepth; depth++ {
		if err := lease.Held(ctx); err != nil {
			return errConversationLocked
		}
		if err := b.executeSingleAgentTurn(ctx, lease, cur); err != nil {
			return err
		}
		if depth >= maxRelayDepth || lease.Held(ctx) != nil {
			break
		}
		next, hasPending := b.findPendingRelayTurn(ctx, cur.ConversationID, cur.GenerationID)
		if !hasPending {
			break
		}
		cur = next
	}
	return nil
}

func (b *Bus) executeSingleAgentTurn(ctx context.Context, lease *redislock.Lease, fields *aiRequestFields) error {
	// 1. 抢锁/接力后校验幂等与会话存活；若在抢锁期间客户已连发新消息，交给外层 Relay 立即接管最新 GenerationID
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
	started := time.Now()

	// 2. 构建会话历史，并自动聚合末尾连续多条未回复客户追问文本与媒体附件
	historyProto, currentAttsProto, coalescedQuestion := b.buildHistoryAttachmentsAndQuestion(
		ctx, sess.ConversationID, sess.SessionID, userMsg,
	)
	userQuestion := coalescedQuestion

	rt, faqPort, aiEngine, promptReader, evalRecorder, _ := b.getDeps()

	// 3. 优先咨询 Go 进程内 FAQPort（仅限无媒体附件的纯文本提问）
	var bridgeCandidates []*aiv1.FaqBridgeCandidate
	if faqPort != nil && len(currentAttsProto) == 0 && userQuestion != "" {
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

	// 监听 Watchdog 锁丢失通道：一旦 Redis 租约意外丢失，立即中止正在进行的 gRPC 推理流
	watchDone := make(chan struct{})
	defer close(watchDone)
	if lease != nil {
		go func() {
			select {
			case <-lease.Lost():
				cancel()
			case <-replyCtx.Done():
			case <-watchDone:
			}
		}()
	}

	var streamErr error
	if aiEngine != nil {
		streamErr = aiEngine.StreamAgentReply(replyCtx, req, func(ev *aiv1.AgentReplyEvent) error {
			if ev == nil {
				return nil
			}
			if lease != nil && lease.Held(replyCtx) != nil {
				return context.Canceled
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

	// 若中途锁租约丢失，标为 ABANDONED 并退回 Outbox 重试
	if lease != nil && lease.Held(ctx) != nil {
		finNow := time.Now()
		_ = b.db.WithContext(ctx).Model(&model.AgentTask{}).Where("task_id = ?", agentTask.TaskID).Updates(map[string]any{
			"status":      "ABANDONED",
			"updated_at":  finNow,
			"finished_at": finNow,
		}).Error
		return errConversationLocked
	}

	// 若中途客户转人工或连发新消息导致轮次被抢占，标为 ABANDONED 并返回 nil，由外层循环立即原地 Relay 最新轮次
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

func (b *Bus) findPendingRelayTurn(ctx context.Context, convID, excludedGenID string) (*aiRequestFields, bool) {
	now := time.Now()
	var humanCnt int64
	_ = b.db.WithContext(ctx).Model(&model.IMSession{}).
		Where("conversation_id = ? AND session_kind = ? AND status = ? AND expires_at > ? AND mode IN ?",
			convID, imservice.KindHuman, imservice.StatusOpen, now, []string{imservice.ModeQueueing, imservice.ModeHumanAgent}).
		Count(&humanCnt).Error
	if humanCnt > 0 {
		return nil, false
	}

	var sess model.IMSession
	if err := b.db.WithContext(ctx).
		Where("conversation_id = ? AND session_kind = ? AND status = ? AND mode = ? AND expires_at > ?",
			convID, imservice.KindAgent, imservice.StatusOpen, imservice.ModeAIAgent, now).
		Order("id DESC").
		First(&sess).Error; err != nil {
		return nil, false
	}
	if sess.CurrentGenerationID == nil {
		return nil, false
	}
	nextGen := strings.TrimSpace(*sess.CurrentGenerationID)
	if !imservice.IsValidID(nextGen) || nextGen == excludedGenID {
		return nil, false
	}
	if b.generationAlreadyPersisted(ctx, nextGen) {
		return nil, false
	}

	var latestMsg model.IMMessage
	if err := b.db.WithContext(ctx).
		Where("conversation_id = ? AND session_id = ? AND sender_type = ?",
			convID, sess.SessionID, imservice.SenderCustomer).
		Order("seq DESC").
		First(&latestMsg).Error; err != nil {
		return nil, false
	}
	return &aiRequestFields{
		ConversationID: convID,
		UserMessageID:  latestMsg.MessageID,
		GenerationID:   nextGen,
	}, true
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

func (b *Bus) buildHistoryAttachmentsAndQuestion(
	ctx context.Context,
	convID, sessID string,
	userMsg model.IMMessage,
) ([]*aiv1.HistoryMessage, []*aiv1.AttachmentMeta, string) {
	var rows []model.IMMessage
	_ = b.db.WithContext(ctx).
		Where("conversation_id = ? AND session_id = ? AND seq <= ?", convID, sessID, userMsg.Seq).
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
			protoAtts = append(protoAtts, &aiv1.AttachmentMeta{
				AttachmentId: a.ID,
				Name:         a.Name,
				Mime:         a.Mime,
				Size:         a.Size,
				SignedUrl:    signedURL,
			})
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

	// 从历史尾部向前回溯同一小会话中连续未回复的 CUSTOMER 消息，合并文本片段与全部附件
	firstPendingIdx := len(history)
	for idx := len(history) - 1; idx >= 0; idx-- {
		if history[idx].GetSenderType() != imservice.SenderCustomer {
			break
		}
		firstPendingIdx = idx
	}

	userWire := imservice.ParseMessageWire(userMsg)
	fallbackQuestion := strings.TrimSpace(userWire.Content)
	if firstPendingIdx >= len(history) {
		return history, nil, fallbackQuestion
	}

	pendingMsgs := history[firstPendingIdx:]
	var currentAtts []*aiv1.AttachmentMeta
	seenAtt := make(map[string]struct{})
	var textPieces []string
	hasNonEmptyText := false

	for _, pm := range pendingMsgs {
		for _, att := range pm.GetAttachments() {
			if id := att.GetAttachmentId(); id != "" {
				if _, exists := seenAtt[id]; !exists {
					seenAtt[id] = struct{}{}
					currentAtts = append(currentAtts, att)
				}
			}
		}
		txt := strings.TrimSpace(pm.GetContent())
		if txt != "" {
			hasNonEmptyText = true
			textPieces = append(textPieces, txt)
		} else if len(pm.GetAttachments()) > 0 {
			if pm.GetMessageType() == imservice.MsgTypeVideo {
				textPieces = append(textPieces, "[视频]")
			} else {
				textPieces = append(textPieces, "[图片]")
			}
		}
	}

	// 若用户连续上传纯图片/视频未打字，保留空字符串以触发下游多模态粘性快速通道；否则用中文分号合并连发追问
	if !hasNonEmptyText {
		return history, currentAtts, ""
	}
	if len(pendingMsgs) == 1 {
		return history, currentAtts, fallbackQuestion
	}
	return history, currentAtts, strings.Join(textPieces, "；")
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
