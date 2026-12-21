package eventbus

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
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

func (b *Bus) acquireConversationLease(ctx context.Context, convID string) (*redislock.Lease, error) {
	ttl := b.outboxLeaseDuration(ws.EventAIReplyRequested)
	if ttl < 5*time.Second {
		ttl = 30 * time.Second
	}
	return b.locks.Acquire(ctx, agentLockPrefix+convID, redislock.NewOwner(), redislock.Options{
		Lease:    ttl,
		Watchdog: true,
	})
}

// watchLease 覆盖整条接力链，包括 FAQ、历史查询和落库。返回前先回收监听协程。
func watchLease(parent context.Context, lost <-chan struct{}) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-lost:
			cancel(errConversationLocked)
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		cancel(nil)
		<-done
	}
}

func held(ctx context.Context, lease *redislock.Lease) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := lease.Held(ctx); err != nil {
		return errConversationLocked
	}
	return nil
}

func (b *Bus) handleAIReplyRequested(ctx context.Context, env kafkaOutboxEnvelope) error {
	initial, ok := parseAIReplyRequestPayload(env.PayloadJSON)
	if !ok {
		return nil
	}
	if exists, err := generationPersisted(b.db.WithContext(ctx), initial.GenerationID); err != nil || exists {
		return err
	}
	lease, err := b.acquireConversationLease(ctx, initial.ConversationID)
	if errors.Is(err, redislock.ErrNotAcquired) {
		sess, err := b.activeSession(ctx, initial.ConversationID, initial.GenerationID)
		if err != nil || sess == nil {
			return err
		}
		return errConversationLocked
	}
	if err != nil {
		return err
	}
	defer lease.Release(nil)
	locked, stop := watchLease(ctx, lease.Lost())
	defer stop()
	err = b.runRelay(locked, lease, initial)
	if cause := context.Cause(locked); cause != nil {
		return cause
	}
	return err
}

// 首轮后最多原地接力五次。中间既不释放会话锁，也不等待下一轮 Outbox 轮询。
func (b *Bus) runRelay(ctx context.Context, lease *redislock.Lease, turn *aiRequestFields) error {
	for depth := 0; ; depth++ {
		if err := held(ctx, lease); err != nil {
			return err
		}
		if err := b.executeSingleAgentTurn(ctx, lease, turn); err != nil {
			return err
		}
		if depth == maxRelayDepth {
			return nil
		}
		next, err := b.findPendingRelayTurn(ctx, turn.ConversationID, turn.GenerationID)
		if err != nil || next == nil {
			return err
		}
		turn = next
	}
}

// activeSession 同一条查询排除人工接管与过期会话。空 generationID 仅用于查找最新一轮。
func (b *Bus) activeSession(ctx context.Context, convID, generationID string) (*model.IMSession, error) {
	db, now := b.db.WithContext(ctx), time.Now()
	human := db.Model(&model.IMSession{}).Select("1").
		Where("conversation_id = ? AND session_kind = ? AND status = ? AND expires_at > ? AND mode IN ?",
			convID, imservice.KindHuman, imservice.StatusOpen, now, []string{imservice.ModeQueueing, imservice.ModeHumanAgent})
	query := db.Where("conversation_id = ? AND session_kind = ? AND status = ? AND mode = ? AND expires_at > ?",
		convID, imservice.KindAgent, imservice.StatusOpen, imservice.ModeAIAgent, now).
		Where("NOT EXISTS (?)", human)
	if generationID != "" {
		query = query.Where("current_generation_id = ?", generationID)
	}
	var sess model.IMSession
	err := query.Order("id DESC").Take(&sess).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &sess, err
}

func generationPersisted(db *gorm.DB, generationID string) (bool, error) {
	var msg model.IMMessage
	err := db.Select("id").Where("source_generation_id = ?", generationID).Take(&msg).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (b *Bus) findPendingRelayTurn(ctx context.Context, convID, excluded string) (*aiRequestFields, error) {
	sess, err := b.activeSession(ctx, convID, "")
	if err != nil || sess == nil || sess.CurrentGenerationID == nil {
		return nil, err
	}
	gen := strings.TrimSpace(*sess.CurrentGenerationID)
	if gen == excluded || !imservice.IsValidID(gen) {
		return nil, nil
	}
	var last model.IMMessage
	err = b.db.WithContext(ctx).Select("message_id").
		Where("conversation_id = ? AND session_id = ? AND sender_type = ?", convID, sess.SessionID, imservice.SenderCustomer).
		Order("seq DESC").Take(&last).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &aiRequestFields{ConversationID: convID, UserMessageID: last.MessageID, GenerationID: gen}, nil
}

func (b *Bus) executeSingleAgentTurn(ctx context.Context, lease *redislock.Lease, turn *aiRequestFields) error {
	sess, err := b.activeSession(ctx, turn.ConversationID, turn.GenerationID)
	if err != nil || sess == nil {
		return err
	}
	if exists, err := generationPersisted(b.db.WithContext(ctx), turn.GenerationID); err != nil || exists {
		return err
	}
	started := time.Now()
	req, err := b.buildRequest(ctx, sess, turn)
	if err != nil || req == nil {
		return err
	}
	deps := b.getDeps()
	if deps.faqPort != nil && len(req.CurrentAttachments) == 0 && req.UserQuestion != "" {
		decision, err := deps.faqPort.MatchQuestion(ctx, req.ConversationId, req.CustomerId, req.UserQuestion, "")
		if err == nil && decision != nil {
			if decision.DirectHit && decision.MatchedFAQ != nil && strings.TrimSpace(decision.MatchedFAQ.AnswerShort) != "" {
				reply := faqReply(decision, time.Since(started).Milliseconds())
				return b.persistReply(ctx, lease, req, reply, deps.evalRecorder)
			}
			req.FaqCandidates = decision.BridgeCandidates
		}
	}
	if err := held(ctx, lease); err != nil {
		return err
	}
	if err := b.createTask(ctx, req); err != nil {
		return err
	}
	if err := b.generateReply(ctx, lease, deps, req, started); err != nil {
		// 父上下文可能已取消，单独收尾 RUNNING 任务，供补偿扫描。
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		return errors.Join(err, abandonTask(b.db.WithContext(cleanup), req.AgentTaskId, time.Now()))
	}
	return nil
}

func (b *Bus) createTask(ctx context.Context, req *aiv1.AgentReplyRequest) error {
	now := time.Now()
	req.AgentTaskId = ids.NewID()
	return b.db.WithContext(ctx).Create(&model.AgentTask{
		TaskID:          req.AgentTaskId,
		ConversationID:  req.ConversationId,
		SessionID:       req.SessionId,
		CustomerID:      req.CustomerId,
		GenerationID:    req.GenerationId,
		SourceMessageID: req.UserMessageId,
		Status:          "RUNNING",
		CreatedAt:       now,
		UpdatedAt:       now,
	}).Error
}
