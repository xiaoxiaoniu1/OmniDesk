package im

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const deliveredRedisPrefix = "im:delivered:"

// ChatService 承载大会话、小会话、消息收发、FAQ 直选、备注、历史同步、已读游标与评价反馈（实现 ws.CommandHandler）。
type ChatService struct {
	cfg    *config.Config
	db     *gorm.DB
	rdb    *redis.Client
	signer *kodo.Signer

	depMu        sync.RWMutex
	sysCfg       port.SysConfigReader
	faqPort      port.FAQPort
	outboxPub    port.OutboxPublisher
	realtimePort port.RealtimePort
	evalRecorder port.EvalTraceRecorder
}

var _ ws.CommandHandler = (*ChatService)(nil)

// NewChatService 创建 IM 核心聊天与会话服务。
func NewChatService(
	cfg *config.Config,
	db *gorm.DB,
	rdb *redis.Client,
	signer *kodo.Signer,
	sysCfg port.SysConfigReader,
	faqPort port.FAQPort,
	outboxPub port.OutboxPublisher,
	realtimePort port.RealtimePort,
	evalRecorder port.EvalTraceRecorder,
) *ChatService {
	if signer == nil && cfg != nil {
		signer = kodo.NewSigner(cfg.Kodo)
	} else if signer == nil {
		signer = kodo.NewSigner(config.KodoConfig{})
	}
	return &ChatService{
		cfg:          cfg,
		db:           db,
		rdb:          rdb,
		signer:       signer,
		sysCfg:       sysCfg,
		faqPort:      faqPort,
		outboxPub:    outboxPub,
		realtimePort: realtimePort,
		evalRecorder: evalRecorder,
	}
}

func (s *ChatService) SetOutboxPublisher(pub port.OutboxPublisher) {
	s.depMu.Lock()
	s.outboxPub = pub
	s.depMu.Unlock()
}

func (s *ChatService) SetRealtimePort(rt port.RealtimePort) {
	s.depMu.Lock()
	s.realtimePort = rt
	s.depMu.Unlock()
}

func (s *ChatService) SetEvalTraceRecorder(rec port.EvalTraceRecorder) {
	s.depMu.Lock()
	s.evalRecorder = rec
	s.depMu.Unlock()
}

func (s *ChatService) SetFAQPort(fp port.FAQPort) {
	s.depMu.Lock()
	s.faqPort = fp
	s.depMu.Unlock()
}

func (s *ChatService) SetSysConfigReader(sc port.SysConfigReader) {
	s.depMu.Lock()
	s.sysCfg = sc
	s.depMu.Unlock()
}

func (s *ChatService) getDeps() (port.SysConfigReader, port.FAQPort, port.OutboxPublisher, port.RealtimePort, port.EvalTraceRecorder) {
	s.depMu.RLock()
	defer s.depMu.RUnlock()
	return s.sysCfg, s.faqPort, s.outboxPub, s.realtimePort, s.evalRecorder
}

func (s *ChatService) notifyOutbox(eventIDs []string) {
	if len(eventIDs) == 0 {
		return
	}
	_, _, pub, _, _ := s.getDeps()
	if pub != nil {
		pub.Notify(eventIDs...)
	}
}

func (s *ChatService) messageMaxLength() int {
	if s.cfg != nil && s.cfg.IM.MessageMaxLength > 0 {
		return s.cfg.IM.MessageMaxLength
	}
	return 4000
}

func (s *ChatService) noteMaxLength() int {
	if s.cfg != nil && s.cfg.IM.NoteMaxLength > 0 {
		return s.cfg.IM.NoteMaxLength
	}
	return 2000
}

func (s *ChatService) historyPageSize() int {
	if s.cfg != nil && s.cfg.IM.HistoryPageSize > 0 {
		return s.cfg.IM.HistoryPageSize
	}
	return 50
}

func (s *ChatService) faqSuggestionsLimit() int {
	if s.cfg != nil && s.cfg.IM.FAQSuggestionsLimit > 0 {
		return s.cfg.IM.FAQSuggestionsLimit
	}
	return 8
}

func (s *ChatService) sessionTTLDuration() time.Duration {
	sec := 90
	if s.cfg != nil && s.cfg.IM.SessionTTLSeconds > 0 {
		sec = s.cfg.IM.SessionTTLSeconds
	}
	return time.Duration(sec) * time.Second
}

func (s *ChatService) clampLimit(limit int) int {
	if limit <= 0 {
		limit = s.historyPageSize()
	}
	if limit > 100 {
		limit = 100
	}
	return limit
}

func (s *ChatService) resolveWelcomeMessage(ctx context.Context) string {
	sysCfg, _, _, _, _ := s.getDeps()
	if sysCfg != nil {
		if msg := strings.TrimSpace(sysCfg.GetWelcomeMessage(ctx)); msg != "" {
			return msg
		}
	}
	var cfgRow model.IMWelcomeConfig
	if err := s.db.WithContext(ctx).Where("config_key = ?", "DEFAULT").First(&cfgRow).Error; err == nil {
		if cfgRow.WelcomeMessage != nil && strings.TrimSpace(*cfgRow.WelcomeMessage) != "" {
			return strings.TrimSpace(*cfgRow.WelcomeMessage)
		}
	}
	return DefaultWelcomeMessage
}

func (s *ChatService) resolveDialogTTLHours(ctx context.Context, db *gorm.DB, kind string) int {
	sysCfg, _, _, _, _ := s.getDeps()
	agentH, humanH := DefaultAgentTTLHours, DefaultHumanTTLHours
	if sysCfg != nil {
		a, h := sysCfg.GetDialogTTLHours(ctx)
		if a > 0 {
			agentH = a
		}
		if h > 0 {
			humanH = h
		}
	} else if db != nil {
		var row model.IMDialogConfig
		if err := db.Where("config_key = ?", "DEFAULT").First(&row).Error; err == nil {
			if row.AgentSessionTTLHours != nil && *row.AgentSessionTTLHours > 0 {
				agentH = *row.AgentSessionTTLHours
			}
			if row.HumanSessionTTLHours != nil && *row.HumanSessionTTLHours > 0 {
				humanH = *row.HumanSessionTTLHours
			}
		}
	}
	if kind == KindHuman {
		return humanH
	}
	return agentH
}

func (s *ChatService) loadWelcomeFAQSuggestions(ctx context.Context) []ws.CardItemWire {
	limit := s.faqSuggestionsLimit()
	_, fp, _, _, _ := s.getDeps()
	if fp != nil {
		items, err := fp.Suggestions(ctx, "", limit)
		if err == nil && len(items) > 0 {
			out := make([]ws.CardItemWire, 0, len(items))
			for _, it := range items {
				out = append(out, ws.CardItemWire{
					FAQID:    it.FAQID,
					Question: it.Question,
					Product:  it.Product,
				})
			}
			return out
		}
	}
	var dbItems []model.FAQItem
	if err := s.db.WithContext(ctx).
		Where("status = ?", "ENABLED").
		Order("priority DESC, id ASC").
		Limit(limit).
		Find(&dbItems).Error; err == nil && len(dbItems) > 0 {
		out := make([]ws.CardItemWire, 0, len(dbItems))
		for _, it := range dbItems {
			out = append(out, ws.CardItemWire{
				FAQID:    it.FAQID,
				Question: it.Question,
				Product:  it.Product,
			})
		}
		return out
	}
	return nil
}

// OpenForCustomer 打开客户唯一的大会话并准备活跃小会话；首次进入助手会话时自动下发欢迎语与 FAQ 推荐卡片。
func (s *ChatService) OpenForCustomer(ctx context.Context, customerID string) (*ConversationDTO, error) {
	customerID = strings.TrimSpace(customerID)
	if !IsValidID(customerID) {
		return nil, errcode.IllegalParam("客户不存在")
	}

	conv, err := s.ensureConversation(ctx, customerID)
	if err != nil {
		return nil, err
	}

	// 只读快路径：当前已有未过期活跃小会话且无待清理过期小会话
	readNow := time.Now()
	if active := s.findActiveSessionReadOnly(ctx, conv.ConversationID, readNow); active != nil {
		var expiredCnt int64
		_ = s.db.WithContext(ctx).Model(&model.IMSession{}).
			Where("conversation_id = ? AND status = ? AND expires_at <= ?", conv.ConversationID, StatusOpen, readNow).
			Count(&expiredCnt).Error
		if expiredCnt == 0 {
			dto := s.buildConversationDTO(ctx, *conv, *active, port.ActorCustomer, customerID)
			return &dto, nil
		}
	}

	welcomeText := s.resolveWelcomeMessage(ctx)
	suggestions := s.loadWelcomeFAQSuggestions(ctx)

	var outDTO ConversationDTO
	var eventIDs []string

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := s.mustLockConversation(tx, conv.ConversationID)
		if err != nil {
			return err
		}
		now := time.Now()
		if err := s.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}
		active, createdAgent, err := s.ensureActiveSessionTx(ctx, tx, locked, now)
		if err != nil {
			return err
		}
		if createdAgent {
			if _, err := s.appendMessageTx(tx, locked, active, appendMsgParams{
				SenderType:  SenderAI,
				SenderID:    AISenderID,
				MessageType: MsgTypeWelcome,
				Text:        welcomeText,
				Audience:    ws.AudienceCustomer,
			}, &eventIDs); err != nil {
				return err
			}
			if len(suggestions) > 0 {
				card := &ws.CardWire{
					Type:  "faq_list",
					Items: suggestions,
				}
				if _, err := s.appendMessageTx(tx, locked, active, appendMsgParams{
					SenderType:  SenderAI,
					SenderID:    AISenderID,
					MessageType: MsgTypeCard,
					Text:        "您可以先看看以下常见问题：",
					Card:        card,
					Audience:    ws.AudienceCustomer,
				}, &eventIDs); err != nil {
					return err
				}
			}
			if err := s.saveSessionAndConvTx(tx, active, locked); err != nil {
				return err
			}
		}
		outDTO = s.buildConversationDTOTx(tx, *locked, *active, port.ActorCustomer, customerID)
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.notifyOutbox(eventIDs)
	return &outDTO, nil
}

func (s *ChatService) ensureConversation(ctx context.Context, customerID string) (*model.IMConversation, error) {
	var found model.IMConversation
	if err := s.db.WithContext(ctx).Where("customer_id = ?", customerID).First(&found).Error; err == nil {
		return &found, nil
	}

	now := time.Now()
	created := model.IMConversation{
		ConversationID: ids.NewID(),
		CustomerID:     customerID,
		NextSeq:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing model.IMConversation
		if err := tx.Where("customer_id = ?", customerID).First(&existing).Error; err == nil {
			created = existing
			return nil
		}
		if err := tx.Create(&created).Error; err != nil {
			return err
		}
		return s.insertMemberIgnoreTx(tx, created.ConversationID, port.ActorCustomer, customerID, now)
	})
	if err != nil {
		var raced model.IMConversation
		if rErr := s.db.WithContext(ctx).Where("customer_id = ?", customerID).First(&raced).Error; rErr == nil {
			return &raced, nil
		}
		return nil, errcode.Internal("会话创建失败")
	}
	return &created, nil
}

func (s *ChatService) findActiveSessionReadOnly(ctx context.Context, convID string, now time.Time) *model.IMSession {
	if human := s.findOpenSession(s.db.WithContext(ctx), convID, KindHuman, now); human != nil && isHumanServing(human) {
		return human
	}
	return s.findOpenSession(s.db.WithContext(ctx), convID, KindAgent, now)
}

func (s *ChatService) findOpenSession(db *gorm.DB, convID, kind string, now time.Time) *model.IMSession {
	var sess model.IMSession
	err := db.Where("conversation_id = ? AND session_kind = ? AND status = ? AND expires_at > ? AND mode <> ?",
		convID, kind, StatusOpen, now, ModeClosed).
		Order("id DESC").
		First(&sess).Error
	if err != nil {
		return nil
	}
	return &sess
}

func isHumanServing(sess *model.IMSession) bool {
	if sess == nil || sess.Status != StatusOpen {
		return false
	}
	return sess.Mode == ModeQueueing || sess.Mode == ModeHumanAgent
}

func (s *ChatService) mustLockConversation(tx *gorm.DB, convID string) (*model.IMConversation, error) {
	if !IsValidID(convID) {
		return nil, errcode.IllegalParam("会话不存在")
	}
	var conv model.IMConversation
	if err := LockForUpdate(tx).Where("conversation_id = ?", convID).First(&conv).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("会话不存在")
		}
		return nil, err
	}
	return &conv, nil
}

func (s *ChatService) lockOpenSessionTx(tx *gorm.DB, convID, kind string, now time.Time) (*model.IMSession, error) {
	found := s.findOpenSession(tx, convID, kind, now)
	if found == nil {
		return nil, nil
	}
	var locked model.IMSession
	if err := LockForUpdate(tx).Where("session_id = ?", found.SessionID).First(&locked).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if locked.Status != StatusOpen || !locked.ExpiresAt.After(now) || locked.Mode == ModeClosed {
		return nil, nil
	}
	return &locked, nil
}

func (s *ChatService) expireSessionsLocked(tx *gorm.DB, convID string, now time.Time) error {
	return tx.Model(&model.IMSession{}).
		Where("conversation_id = ? AND status = ? AND expires_at <= ?", convID, StatusOpen, now).
		Updates(map[string]any{
			"status":                StatusEnded,
			"mode":                  ModeClosed,
			"current_generation_id": nil,
			"ended_at":              now,
			"updated_at":            now,
		}).Error
}

func (s *ChatService) ensureActiveSessionTx(ctx context.Context, tx *gorm.DB, conv *model.IMConversation, now time.Time) (*model.IMSession, bool, error) {
	human, err := s.lockOpenSessionTx(tx, conv.ConversationID, KindHuman, now)
	if err != nil {
		return nil, false, err
	}
	if human != nil && isHumanServing(human) {
		return human, false, nil
	}
	return s.ensureAgentSessionTx(ctx, tx, conv, now)
}

func (s *ChatService) ensureAgentSessionTx(ctx context.Context, tx *gorm.DB, conv *model.IMConversation, now time.Time) (*model.IMSession, bool, error) {
	agent, err := s.lockOpenSessionTx(tx, conv.ConversationID, KindAgent, now)
	if err != nil {
		return nil, false, err
	}
	if agent != nil {
		return agent, false, nil
	}
	sess, err := s.insertSessionTx(ctx, tx, conv, KindAgent, ModeAIAgent, nil, now)
	if err != nil {
		return nil, false, err
	}
	return sess, true, nil
}

func (s *ChatService) insertSessionTx(ctx context.Context, tx *gorm.DB, conv *model.IMConversation, kind, mode string, staffID *string, now time.Time) (*model.IMSession, error) {
	hours := s.resolveDialogTTLHours(ctx, tx, kind)
	sess := &model.IMSession{
		SessionID:       ids.NewID(),
		ConversationID:  conv.ConversationID,
		CustomerID:      conv.CustomerID,
		SessionKind:     kind,
		Mode:            mode,
		AssignedStaffID: staffID,
		Status:          StatusOpen,
		StartedAt:       now,
		ExpiresAt:       now.Add(time.Duration(hours) * time.Hour),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := tx.Create(sess).Error; err != nil {
		return nil, err
	}
	return sess, nil
}

func (s *ChatService) insertMemberIgnoreTx(tx *gorm.DB, convID, actorType, actorID string, now time.Time) error {
	var existing model.IMConversationMember
	if err := tx.Where("conversation_id = ? AND actor_type = ? AND actor_id = ?", convID, actorType, actorID).
		First(&existing).Error; err == nil {
		return nil
	}
	member := model.IMConversationMember{
		MemberID:       ids.NewID(),
		ConversationID: convID,
		ActorType:      actorType,
		ActorID:        actorID,
		LastReadSeq:    0,
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&member).Error
}

func (s *ChatService) saveSessionAndConvTx(tx *gorm.DB, sess *model.IMSession, conv *model.IMConversation) error {
	if err := tx.Model(&model.IMSession{}).Where("id = ?", sess.ID).Updates(map[string]any{
		"mode":                  sess.Mode,
		"assigned_staff_id":     sess.AssignedStaffID,
		"current_generation_id": sess.CurrentGenerationID,
		"status":                sess.Status,
		"expires_at":            sess.ExpiresAt,
		"ended_at":              sess.EndedAt,
		"updated_at":            sess.UpdatedAt,
	}).Error; err != nil {
		return err
	}
	return tx.Model(&model.IMConversation{}).Where("id = ?", conv.ID).Updates(map[string]any{
		"next_seq":   conv.NextSeq,
		"updated_at": conv.UpdatedAt,
	}).Error
}

type appendMsgParams struct {
	SenderType         string
	SenderID           string
	ClientMsgID        *string
	SourceGenerationID *string
	MessageType        string
	URL                *string
	Text               string
	FAQID              string
	Detail             string
	Sources            []ws.SourceWire
	Card               *ws.CardWire
	Attachments        []ws.AttachmentWire
	Audience           string
}

func (s *ChatService) appendMessageTx(
	tx *gorm.DB,
	conv *model.IMConversation,
	sess *model.IMSession,
	params appendMsgParams,
	eventIDs *[]string,
) (ws.MessageWire, error) {
	seq := conv.NextSeq
	conv.NextSeq = seq + 1
	now := time.Now()
	conv.UpdatedAt = now
	sess.UpdatedAt = now

	contentJSON := EncodeContentJSON(ContentPayloadOptions{
		Text:        params.Text,
		FAQID:       params.FAQID,
		Detail:      params.Detail,
		Sources:     params.Sources,
		Card:        params.Card,
		Attachments: params.Attachments,
	})

	msg := model.IMMessage{
		MessageID:          ids.NewID(),
		ConversationID:     conv.ConversationID,
		SessionID:          sess.SessionID,
		Seq:                seq,
		SenderType:         params.SenderType,
		SenderID:           params.SenderID,
		ClientMsgID:        params.ClientMsgID,
		SourceGenerationID: params.SourceGenerationID,
		MessageType:        params.MessageType,
		URL:                params.URL,
		ContentJSON:        contentJSON,
		CreatedAt:          now,
	}
	if err := tx.Create(&msg).Error; err != nil {
		return ws.MessageWire{}, err
	}

	wire := ParseMessageWire(msg)
	staffID := ""
	if sess.AssignedStaffID != nil {
		staffID = *sess.AssignedStaffID
	}
	evID, err := s.saveOutboxTx(tx, ws.EventMessageCreated, conv.ConversationID,
		ws.BuildOutboxPayload(params.Audience, conv.CustomerID, staffID, &seq, "", ws.BuildMessageCreated(wire)), now)
	if err != nil {
		return ws.MessageWire{}, err
	}
	if eventIDs != nil {
		*eventIDs = append(*eventIDs, evID)
	}
	return wire, nil
}

func (s *ChatService) saveOutboxTx(tx *gorm.DB, eventType, aggregateID, payloadJSON string, now time.Time) (string, error) {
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

// SendMessage 落库客户或坐席消息（支持 client_msg_id 幂等去重与图片/视频附件绑定），AI 模式下触发 ai.reply.requested。
func (s *ChatService) SendMessage(
	ctx context.Context,
	actorType, actorID, conversationID, clientMsgID, content string,
	attachmentIDs []string,
) (*ws.MessageWire, error) {
	conversationID = strings.TrimSpace(conversationID)
	clientMsgID = strings.TrimSpace(clientMsgID)
	if !IsValidID(conversationID) {
		return nil, errcode.IllegalParam("会话不存在")
	}
	if !IsValidClientMsgID(clientMsgID) {
		return nil, errcode.IllegalParam("消息编号不合法")
	}

	var text string
	if len(attachmentIDs) > 0 && strings.TrimSpace(content) == "" {
		text = ""
	} else {
		var err error
		text, err = RequireText(content, s.messageMaxLength())
		if err != nil {
			return nil, err
		}
	}

	senderType := SenderCustomer
	if actorType == port.ActorStaff {
		senderType = SenderStaff
	}

	var outWire ws.MessageWire
	var eventIDs []string

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := s.mustLockConversation(tx, conversationID)
		if err != nil {
			return err
		}
		now := time.Now()
		if err := s.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}

		var sess *model.IMSession
		if actorType == port.ActorCustomer {
			if locked.CustomerID != actorID {
				return errcode.Forbidden("没有会话权限")
			}
			sess, _, err = s.ensureActiveSessionTx(ctx, tx, locked, now)
			if err != nil {
				return err
			}
		} else if actorType == port.ActorStaff {
			sess, err = s.lockOpenSessionTx(tx, locked.ConversationID, KindHuman, now)
			if err != nil {
				return err
			}
			if sess == nil || sess.Mode != ModeHumanAgent || sess.AssignedStaffID == nil || *sess.AssignedStaffID != actorID {
				return errcode.Forbidden("没有接待权限")
			}
		} else {
			return errcode.Forbidden("身份不合法")
		}

		if sess == nil || sess.Status == StatusEnded || sess.Mode == ModeClosed {
			return errcode.IllegalParam("会话已结束")
		}

		// 幂等检查：(sender_type, sender_id, client_msg_id)
		var existing model.IMMessage
		if err := tx.Where("sender_type = ? AND sender_id = ? AND client_msg_id = ?", senderType, actorID, clientMsgID).
			First(&existing).Error; err == nil {
			if existing.ConversationID != conversationID {
				return errcode.IllegalParam("消息编号已被使用")
			}
			outWire = ParseMessageWire(existing)
			return nil
		}

		// 准备并加锁校验媒体附件
		attachments, msgType, singleURL, err := s.prepareAttachmentsTx(tx, actorType, actorID, conversationID, attachmentIDs)
		if err != nil {
			return err
		}

		var genIDPtr *string
		if actorType == port.ActorCustomer && sess.SessionKind == KindAgent && sess.Mode == ModeAIAgent &&
			(msgType == MsgTypeText || msgType == MsgTypeImage || msgType == MsgTypeVideo) {
			gid := ids.NewID()
			genIDPtr = &gid
			sess.CurrentGenerationID = &gid
		}

		audience := audienceForSession(sess)
		cMsgCopy := clientMsgID
		msgWire, err := s.appendMessageTx(tx, locked, sess, appendMsgParams{
			SenderType:  senderType,
			SenderID:    actorID,
			ClientMsgID: &cMsgCopy,
			MessageType: msgType,
			URL:         singleURL,
			Text:        text,
			Attachments: attachments,
			Audience:    audience,
		}, &eventIDs)
		if err != nil {
			return err
		}

		if len(attachments) > 0 {
			if err := s.bindAttachmentsTx(tx, attachments, msgWire.MessageID); err != nil {
				return err
			}
		}

		if genIDPtr != nil {
			msgWire.TurnGenerationID = genIDPtr
			reqEv := ws.BuildAIReplyRequested(conversationID, msgWire.MessageID, *genIDPtr)
			evID, err := s.saveOutboxTx(tx, ws.EventAIReplyRequested, conversationID,
				ws.BuildOutboxPayload(ws.AudienceCustomer, locked.CustomerID, "", nil, "", reqEv), now)
			if err != nil {
				return err
			}
			eventIDs = append(eventIDs, evID)
		}

		if err := s.saveSessionAndConvTx(tx, sess, locked); err != nil {
			return err
		}
		outWire = msgWire
		return nil
	})
	if err != nil {
		// 并发唯一键冲突兜底回读幂等结果
		var dup model.IMMessage
		if dErr := s.db.WithContext(ctx).
			Where("sender_type = ? AND sender_id = ? AND client_msg_id = ?", senderType, actorID, clientMsgID).
			First(&dup).Error; dErr == nil && dup.ConversationID == conversationID {
			w := ParseMessageWire(dup)
			return &w, nil
		}
		return nil, err
	}

	s.notifyOutbox(eventIDs)
	return &outWire, nil
}

func (s *ChatService) prepareAttachmentsTx(
	tx *gorm.DB,
	actorType, actorID, conversationID string,
	attachmentIDs []string,
) ([]ws.AttachmentWire, string, *string, error) {
	if len(attachmentIDs) == 0 {
		return nil, MsgTypeText, nil, nil
	}
	if actorType != port.ActorCustomer || len(attachmentIDs) > 10 {
		return nil, "", nil, errcode.IllegalParam("附件参数不合法")
	}
	seen := make(map[string]struct{}, len(attachmentIDs))
	sortedIDs := make([]string, 0, len(attachmentIDs))
	for _, id := range attachmentIDs {
		if !IsValidID(id) {
			return nil, "", nil, errcode.IllegalParam("附件参数不合法")
		}
		if _, dup := seen[id]; dup {
			return nil, "", nil, errcode.IllegalParam("附件参数不合法")
		}
		seen[id] = struct{}{}
		sortedIDs = append(sortedIDs, id)
	}
	sort.Strings(sortedIDs)

	byID := make(map[string]model.IMAttachment, len(sortedIDs))
	for _, id := range sortedIDs {
		var att model.IMAttachment
		if err := LockForUpdate(tx).Where("attachment_id = ?", id).First(&att).Error; err != nil {
			return nil, "", nil, errcode.Forbidden("没有附件权限")
		}
		if att.CustomerID != actorID || att.ConversationID != conversationID {
			return nil, "", nil, errcode.Forbidden("没有附件权限")
		}
		if att.State != "READY" || (att.MessageID != nil && *att.MessageID != "") {
			return nil, "", nil, errcode.IllegalParam("附件尚未就绪或已经发送")
		}
		byID[id] = att
	}

	allImages := true
	allVideos := true
	wires := make([]ws.AttachmentWire, 0, len(attachmentIDs))
	var firstObjectKey string
	for i, id := range attachmentIDs {
		att := byID[id]
		if i == 0 {
			firstObjectKey = att.ObjectKey
		}
		allImages = allImages && strings.HasPrefix(att.Mime, "image/")
		allVideos = allVideos && strings.HasPrefix(att.Mime, "video/")
		wires = append(wires, ws.AttachmentWire{
			ID:   att.AttachmentID,
			Name: att.Name,
			Mime: att.Mime,
			Size: att.Size,
		})
	}

	var msgType string
	if allImages {
		if len(wires) > 10 {
			return nil, "", nil, errcode.IllegalParam("每次最多发送 10 张图片")
		}
		msgType = MsgTypeImage
	} else if allVideos {
		if len(wires) > 1 {
			return nil, "", nil, errcode.IllegalParam("每次最多发送 1 个视频")
		}
		msgType = MsgTypeVideo
	} else {
		return nil, "", nil, errcode.IllegalParam("图片和视频请分开发送")
	}

	var singleURL *string
	if len(wires) == 1 && firstObjectKey != "" {
		u := s.signer.PrivateDownloadURL(firstObjectKey, 7*24*time.Hour)
		singleURL = &u
	}
	return wires, msgType, singleURL, nil
}

func (s *ChatService) bindAttachmentsTx(tx *gorm.DB, attachments []ws.AttachmentWire, messageID string) error {
	for _, att := range attachments {
		res := tx.Model(&model.IMAttachment{}).
			Where("attachment_id = ? AND state = ? AND message_id IS NULL", att.ID, "READY").
			Update("message_id", messageID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errcode.IllegalParam("附件已被使用")
		}
	}
	return nil
}

// SelectFAQ 处理客户点击 FAQ 卡片词条：在同一事务内原子写入客户标准问与固定 AI 答案。
func (s *ChatService) SelectFAQ(
	ctx context.Context,
	actorType, actorID, conversationID, clientMsgID, faqID string,
) (*ws.MessageWire, error) {
	started := time.Now()
	if actorType != port.ActorCustomer {
		return nil, errcode.Forbidden("没有会话权限")
	}
	conversationID = strings.TrimSpace(conversationID)
	clientMsgID = strings.TrimSpace(clientMsgID)
	faqID = strings.TrimSpace(faqID)
	if !IsValidID(conversationID) {
		return nil, errcode.IllegalParam("会话不存在")
	}
	if !IsValidClientMsgID(clientMsgID) {
		return nil, errcode.IllegalParam("消息编号不合法")
	}
	if !IsValidID(faqID) {
		return nil, errcode.IllegalParam("问题已更新，请重新选择")
	}

	if err := s.CheckReadable(ctx, actorType, actorID, conversationID); err != nil {
		return nil, err
	}

	faqDetail, err := s.lookupEnabledFAQ(ctx, faqID)
	if err != nil || faqDetail == nil || strings.TrimSpace(faqDetail.Question) == "" || strings.TrimSpace(faqDetail.AnswerShort) == "" {
		return nil, errcode.IllegalParam("问题已更新，请重新选择")
	}

	question, err := RequireText(faqDetail.Question, s.messageMaxLength())
	if err != nil {
		return nil, err
	}

	var sources []ws.SourceWire
	if strings.TrimSpace(faqDetail.SourceURL) != "" {
		title := strings.TrimSpace(faqDetail.SourceArticle)
		if title == "" {
			title = faqDetail.Question
		}
		sources = append(sources, ws.SourceWire{Title: title, URL: strings.TrimSpace(faqDetail.SourceURL)})
	}

	var outUserMsg ws.MessageWire
	var outAIMsgID string
	var eventIDs []string

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := s.mustLockConversation(tx, conversationID)
		if err != nil {
			return err
		}
		if locked.CustomerID != actorID {
			return errcode.Forbidden("没有会话权限")
		}
		now := time.Now()
		if err := s.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}
		sess, _, err := s.ensureActiveSessionTx(ctx, tx, locked, now)
		if err != nil {
			return err
		}
		if sess.SessionKind != KindAgent || sess.Mode != ModeAIAgent {
			return errcode.IllegalParam("当前是人工会话，不能点击 FAQ")
		}

		// 幂等检查
		var existing model.IMMessage
		if err := tx.Where("sender_type = ? AND sender_id = ? AND client_msg_id = ?", SenderCustomer, actorID, clientMsgID).
			First(&existing).Error; err == nil {
			if existing.ConversationID != conversationID {
				return errcode.IllegalParam("消息编号已被使用")
			}
			outUserMsg = ParseMessageWire(existing)
			return nil
		}

		genID := ids.NewID()
		cMsgCopy := clientMsgID
		userWire, err := s.appendMessageTx(tx, locked, sess, appendMsgParams{
			SenderType:  SenderCustomer,
			SenderID:    actorID,
			ClientMsgID: &cMsgCopy,
			MessageType: MsgTypeText,
			Text:        question,
			Audience:    ws.AudienceCustomer,
		}, &eventIDs)
		if err != nil {
			return err
		}
		userWire.TurnGenerationID = &genID

		aiWire, err := s.appendMessageTx(tx, locked, sess, appendMsgParams{
			SenderType:         SenderAI,
			SenderID:           AISenderID,
			SourceGenerationID: &genID,
			MessageType:        MsgTypeText,
			Text:               faqDetail.AnswerShort,
			FAQID:              faqDetail.FAQID,
			Detail:             faqDetail.AnswerDetail,
			Sources:            sources,
			Audience:           ws.AudienceCustomer,
		}, &eventIDs)
		if err != nil {
			return err
		}

		finishEv := ws.BuildAIMessageFinish(conversationID, genID, aiWire.MessageID, aiWire.Seq)
		fEvID, err := s.saveOutboxTx(tx, ws.EventAIMessageFinish, conversationID,
			ws.BuildOutboxPayload(ws.AudienceCustomer, locked.CustomerID, "", nil, "", finishEv), now)
		if err != nil {
			return err
		}
		eventIDs = append(eventIDs, fEvID)

		sess.CurrentGenerationID = nil
		if err := s.saveSessionAndConvTx(tx, sess, locked); err != nil {
			return err
		}
		outUserMsg = userWire
		outAIMsgID = aiWire.MessageID
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.notifyOutbox(eventIDs)
	if outAIMsgID != "" {
		_, _, _, _, rec := s.getDeps()
		if rec != nil {
			_ = rec.RecordTrace(ctx, port.EvalTraceInput{
				ConversationID: conversationID,
				SessionID:      outUserMsg.SessionID,
				UserMessageID:  outUserMsg.MessageID,
				AIMessageID:    outAIMsgID,
				UserQuestion:   question,
				Channel:        "FAQ_DIRECT",
				MatchedFAQID:   faqDetail.FAQID,
				FAQMatchType:   "SELECT",
				AnswerText:     faqDetail.AnswerShort,
				AnswerStatus:   "FAQ",
				ElapsedMs:      time.Since(started).Milliseconds(),
			})
		}
	}
	return &outUserMsg, nil
}

func (s *ChatService) lookupEnabledFAQ(ctx context.Context, faqID string) (*port.FAQItemDetail, error) {
	_, fp, _, _, _ := s.getDeps()
	if fp != nil {
		item, err := fp.GetEnabledByID(ctx, faqID)
		if err == nil && item != nil {
			return item, nil
		}
	}
	var row model.FAQItem
	if err := s.db.WithContext(ctx).Where("faq_id = ? AND status = ?", faqID, "ENABLED").First(&row).Error; err != nil {
		return nil, err
	}
	return &port.FAQItemDetail{
		FAQID:         row.FAQID,
		Product:       row.Product,
		Question:      row.Question,
		AnswerShort:   row.AnswerShort,
		AnswerDetail:  row.AnswerDetail,
		SourceURL:     row.SourceURL,
		SourceArticle: row.SourceArticle,
	}, nil
}

// AddNote 新增坐席内部备注（不占大会话消息 seq，通过 SkipSessionID 推给同一坐席的其他标签页）。
func (s *ChatService) AddNote(ctx context.Context, staffID, conversationID, content, originSessionID string) (*ws.NoteWire, error) {
	text, err := RequireText(content, s.noteMaxLength())
	if err != nil {
		return nil, err
	}
	skipID := ""
	if IsValidID(originSessionID) {
		skipID = originSessionID
	}

	var outNote ws.NoteWire
	var eventIDs []string

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := s.mustLockConversation(tx, conversationID)
		if err != nil {
			return err
		}
		now := time.Now()
		if err := s.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}
		human, err := s.lockOpenSessionTx(tx, locked.ConversationID, KindHuman, now)
		if err != nil {
			return err
		}
		if human == nil || human.Mode != ModeHumanAgent || human.AssignedStaffID == nil || *human.AssignedStaffID != staffID {
			return errcode.Forbidden("没有接待权限")
		}

		note := model.IMStaffNote{
			NoteID:         ids.NewID(),
			ConversationID: locked.ConversationID,
			SessionID:      human.SessionID,
			StaffID:        staffID,
			Content:        text,
			CreatedAt:      now,
		}
		if err := tx.Create(&note).Error; err != nil {
			return err
		}

		human.UpdatedAt = now
		locked.UpdatedAt = now
		if err := s.saveSessionAndConvTx(tx, human, locked); err != nil {
			return err
		}

		outNote = ws.NoteWire{
			NoteID:         note.NoteID,
			ConversationID: note.ConversationID,
			SessionID:      note.SessionID,
			StaffID:        note.StaffID,
			Content:        note.Content,
			ServerTime:     note.CreatedAt.UnixMilli(),
		}
		evID, err := s.saveOutboxTx(tx, ws.EventStaffNoteCreated, locked.ConversationID,
			ws.BuildOutboxPayload(ws.AudienceAssigned, locked.CustomerID, staffID, nil, skipID, ws.BuildStaffNoteCreated(outNote)), now)
		if err != nil {
			return err
		}
		eventIDs = append(eventIDs, evID)
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.notifyOutbox(eventIDs)
	return &outNote, nil
}

// Sync 按 (lastReceivedSeq, watermark] 区间补齐断线期间缺失的历史消息。
func (s *ChatService) Sync(ctx context.Context, actorType, actorID, conversationID string, lastReceivedSeq int64, limit int) (*ws.SyncPage, error) {
	conv, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	watermark := conv.NextSeq - 1
	if lastReceivedSeq < 0 || lastReceivedSeq > watermark {
		return nil, errcode.IllegalParam("同步序号超出范围")
	}

	pageSize := s.clampLimit(limit)
	q := s.db.WithContext(ctx).Where("conversation_id = ? AND seq > ? AND seq <= ?", conversationID, lastReceivedSeq, watermark)
	if actorType == port.ActorStaff {
		q = s.excludeStaffHiddenNotices(q)
	}
	var rows []model.IMMessage
	if err := q.Order("seq ASC").Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, err
	}

	msgs := make([]ws.MessageWire, 0, len(rows))
	for _, r := range rows {
		msgs = append(msgs, ParseMessageWire(r))
	}
	return &ws.SyncPage{
		Watermark: watermark,
		Messages:  msgs,
	}, nil
}

// MarkRead 单调推进成员已读游标并实时向对端连接广播 conversation.read。
func (s *ChatService) MarkRead(ctx context.Context, actorType, actorID, conversationID string, readSeq int64) (int64, error) {
	conv, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	if err != nil {
		return 0, err
	}
	if readSeq < 0 {
		return 0, errcode.IllegalParam("已读序号不合法")
	}
	maxSeq := conv.NextSeq - 1

	var member model.IMConversationMember
	if err := s.db.WithContext(ctx).
		Where("conversation_id = ? AND actor_type = ? AND actor_id = ?", conversationID, actorType, actorID).
		First(&member).Error; err != nil {
		return 0, nil
	}
	if readSeq > maxSeq || readSeq <= member.LastReadSeq {
		return member.LastReadSeq, nil
	}

	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&model.IMConversationMember{}).
		Where("conversation_id = ? AND actor_type = ? AND actor_id = ? AND last_read_seq < ?",
			conversationID, actorType, actorID, readSeq).
		Updates(map[string]any{
			"last_read_seq": readSeq,
			"updated_at":    now,
		}).Error

	s.broadcastCursor(ctx, *conv, actorType, ws.EventConversationRead, "read_seq", readSeq)
	return readSeq, nil
}

// AckDelivered 在 Redis 中单调记录当前连接送达游标并广播 message.delivery。
func (s *ChatService) AckDelivered(ctx context.Context, connSessionID, actorType, actorID, conversationID string, deliveredSeq int64) (int64, error) {
	conv, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	if err != nil {
		return 0, err
	}
	if deliveredSeq < 0 || !IsValidID(connSessionID) {
		return 0, errcode.IllegalParam("送达序号不合法")
	}
	maxSeq := conv.NextSeq - 1

	var prev int64
	key := deliveredRedisPrefix + connSessionID + ":" + conversationID
	if s.rdb != nil {
		if raw, err := s.rdb.Get(ctx, key).Result(); err == nil {
			prev, _ = strconv.ParseInt(raw, 10, 64)
		}
	}
	if deliveredSeq > maxSeq || deliveredSeq <= prev {
		return prev, nil
	}
	if s.rdb != nil {
		_ = s.rdb.Set(ctx, key, strconv.FormatInt(deliveredSeq, 10), s.sessionTTLDuration()).Err()
	}

	s.broadcastCursor(ctx, *conv, actorType, ws.EventMessageDelivery, "delivered_seq", deliveredSeq)
	return deliveredSeq, nil
}

func (s *ChatService) broadcastCursor(ctx context.Context, conv model.IMConversation, actorType, eventType, field string, seq int64) {
	_, _, _, rt, _ := s.getDeps()
	if rt == nil {
		return
	}
	human := s.findOpenSession(s.db.WithContext(ctx), conv.ConversationID, KindHuman, time.Now())
	audience := ws.AudienceCustomer
	staffID := ""
	if actorType == port.ActorCustomer {
		if human != nil && human.AssignedStaffID != nil && *human.AssignedStaffID != "" {
			audience = ws.AudienceCustomerAssigned
			staffID = *human.AssignedStaffID
		} else if human != nil && human.Mode == ModeQueueing {
			audience = ws.AudienceCustomerAllStaff
		}
	} else {
		audience = ws.AudienceCustomerAssigned
		if human != nil && human.AssignedStaffID != nil {
			staffID = *human.AssignedStaffID
		}
	}
	frame := ws.BuildCursor(eventType, "", conv.ConversationID, field, seq, actorType).Marshal()
	_ = rt.DeliverToAudience(ctx, port.AudienceDelivery{
		Audience:        audience,
		ConversationID:  conv.ConversationID,
		CustomerID:      conv.CustomerID,
		AssignedStaffID: staffID,
		FrameJSON:       frame,
	})
}

// ListMessages 按 before_seq 向前分页查询会话消息，页内按 seq 升序返回。
func (s *ChatService) ListMessages(ctx context.Context, actorType, actorID, conversationID string, beforeSeq *int64, limit int) ([]MessageDTO, error) {
	if _, err := s.requireReadable(ctx, actorType, actorID, conversationID); err != nil {
		return nil, err
	}
	pageSize := s.clampLimit(limit)
	q := s.db.WithContext(ctx).Where("conversation_id = ?", conversationID)
	if beforeSeq != nil {
		q = q.Where("seq < ?", *beforeSeq)
	}
	if actorType == port.ActorStaff {
		q = s.excludeStaffHiddenNotices(q)
	}
	var rows []model.IMMessage
	if err := q.Order("seq DESC").Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, err
	}
	// 翻转为 seq 升序
	for l, r := 0, len(rows)-1; l < r; l, r = l+1, r-1 {
		rows[l], rows[r] = rows[r], rows[l]
	}
	out := make([]MessageDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, MessageDTOFromWire(ParseMessageWire(r)))
	}
	return out, nil
}

// ListNotes 按 before_id 锚点分页查询坐席内部备注，页内按创建时间升序返回。
func (s *ChatService) ListNotes(ctx context.Context, staffID, conversationID, beforeNoteID string, limit int) ([]NoteDTO, error) {
	conv, err := s.requireReadable(ctx, port.ActorStaff, staffID, conversationID)
	if err != nil {
		return nil, err
	}
	if err := s.assertCanReadNotes(ctx, staffID, conv.ConversationID); err != nil {
		return nil, err
	}

	pageSize := s.clampLimit(limit)
	q := s.db.WithContext(ctx).Where("conversation_id = ?", conversationID)
	if strings.TrimSpace(beforeNoteID) != "" {
		var anchor model.IMStaffNote
		if err := s.db.WithContext(ctx).Where("note_id = ?", strings.TrimSpace(beforeNoteID)).First(&anchor).Error; err != nil || anchor.ConversationID != conversationID {
			return nil, errcode.IllegalParam("备注不存在")
		}
		q = q.Where("(created_at < ? OR (created_at = ? AND id < ?))", anchor.CreatedAt, anchor.CreatedAt, anchor.ID)
	}
	var rows []model.IMStaffNote
	if err := q.Order("created_at DESC, id DESC").Limit(pageSize).Find(&rows).Error; err != nil {
		return nil, err
	}
	for l, r := 0, len(rows)-1; l < r; l, r = l+1, r-1 {
		rows[l], rows[r] = rows[r], rows[l]
	}
	out := make([]NoteDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, NoteDTO{
			NoteID:         r.NoteID,
			ConversationID: r.ConversationID,
			SessionID:      r.SessionID,
			StaffID:        r.StaffID,
			Content:        r.Content,
			ServerTime:     r.CreatedAt.UnixMilli(),
		})
	}
	return out, nil
}

// ListForStaff 查询坐席工作台可见会话列表（待领取排队 + 本人接待/已结束 + 他人接待中），批量聚合摘要与未读数。
func (s *ChatService) ListForStaff(ctx context.Context, staffID string) ([]AdminConversationDTO, error) {
	now := time.Now()
	var sessions []model.IMSession
	err := s.db.WithContext(ctx).
		Where(`session_kind = ? AND (
			(status = ? AND expires_at > ? AND mode = ? AND (assigned_staff_id IS NULL OR assigned_staff_id = ''))
			OR (assigned_staff_id = ? AND status = ? AND expires_at > ? AND mode IN ?)
			OR (assigned_staff_id = ? AND status = ?)
			OR (assigned_staff_id IS NOT NULL AND assigned_staff_id <> '' AND assigned_staff_id <> ? AND status = ? AND expires_at > ? AND mode = ?)
		)`,
			KindHuman,
			StatusOpen, now, ModeQueueing,
			staffID, StatusOpen, now, []string{ModeQueueing, ModeHumanAgent},
			staffID, StatusEnded,
			staffID, StatusOpen, now, ModeHumanAgent,
		).
		Order("CASE WHEN status = 'OPEN' THEN 0 ELSE 1 END, updated_at DESC, id DESC").
		Limit(200).
		Find(&sessions).Error
	if err != nil {
		return nil, err
	}
	if len(sessions) == 0 {
		return []AdminConversationDTO{}, nil
	}

	chosenOrder := make([]string, 0, len(sessions))
	chosenMap := make(map[string]model.IMSession, len(sessions))
	for _, sess := range sessions {
		if _, exists := chosenMap[sess.ConversationID]; !exists {
			chosenMap[sess.ConversationID] = sess
			chosenOrder = append(chosenOrder, sess.ConversationID)
		}
	}

	var convRows []model.IMConversation
	_ = s.db.WithContext(ctx).Where("conversation_id IN ?", chosenOrder).Find(&convRows).Error
	convMap := make(map[string]model.IMConversation, len(convRows))
	for _, c := range convRows {
		convMap[c.ConversationID] = c
	}

	var adminUsers []model.AdminUser
	_ = s.db.WithContext(ctx).Find(&adminUsers).Error
	staffNames := make(map[string]string, len(adminUsers))
	for _, u := range adminUsers {
		name := strings.TrimSpace(u.Nickname)
		if name == "" {
			name = u.Email
		}
		staffNames[u.UserID] = name
	}

	var members []model.IMConversationMember
	_ = s.db.WithContext(ctx).Where("conversation_id IN ?", chosenOrder).Find(&members).Error
	memberReadMap := make(map[string]int64, len(members))
	for _, m := range members {
		memberReadMap[m.ConversationID+":"+m.ActorType+":"+m.ActorID] = m.LastReadSeq
	}

	var allMsgs []model.IMMessage
	_ = s.db.WithContext(ctx).Where("conversation_id IN ?", chosenOrder).Order("seq ASC").Find(&allMsgs).Error
	latestMsg := make(map[string]model.IMMessage)
	firstCustMsg := make(map[string]model.IMMessage)
	latestCustMsg := make(map[string]model.IMMessage)
	unreadCounts := make(map[string]int)

	for _, m := range allMsgs {
		latestMsg[m.ConversationID] = m
		if m.SenderType == SenderCustomer {
			if _, ok := firstCustMsg[m.ConversationID]; !ok {
				firstCustMsg[m.ConversationID] = m
			}
			latestCustMsg[m.ConversationID] = m
			staffRead := memberReadMap[m.ConversationID+":"+port.ActorStaff+":"+staffID]
			if m.Seq > staffRead {
				unreadCounts[m.ConversationID]++
			}
		}
	}

	result := make([]AdminConversationDTO, 0, len(chosenOrder))
	for _, convID := range chosenOrder {
		conv, ok := convMap[convID]
		if !ok {
			continue
		}
		sess := chosenMap[convID]
		dto := s.assembleAdminConversationDTO(conv, sess, staffID, staffNames, memberReadMap, latestMsg[convID], firstCustMsg[convID], latestCustMsg[convID], unreadCounts[convID])
		result = append(result, dto)
	}
	return result, nil
}

// FAQSuggestions 查询会话常驻 FAQ 推荐词条。
func (s *ChatService) FAQSuggestions(ctx context.Context, customerID, conversationID string, limit, offset int, product, keyword string) ([]FAQSuggestionDTO, error) {
	if !IsValidID(customerID) {
		return nil, errcode.IllegalParam("客户不存在")
	}
	if err := s.CheckReadable(ctx, port.ActorCustomer, customerID, conversationID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 8
	}
	if limit > 50 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	kw := strings.TrimSpace(keyword)
	prod := strings.TrimSpace(product)

	_, fp, _, _, _ := s.getDeps()
	if fp != nil && kw == "" && offset == 0 {
		items, err := fp.Suggestions(ctx, prod, limit)
		if err == nil {
			out := make([]FAQSuggestionDTO, 0, len(items))
			for _, it := range items {
				out = append(out, FAQSuggestionDTO{
					FAQID:    it.FAQID,
					Question: it.Question,
					Product:  it.Product,
				})
			}
			return out, nil
		}
	} else if fp != nil && kw != "" && offset == 0 {
		items, err := fp.SearchSuggestions(ctx, kw, prod, limit)
		if err == nil {
			out := make([]FAQSuggestionDTO, 0, len(items))
			for _, it := range items {
				out = append(out, FAQSuggestionDTO{
					FAQID:    it.FAQID,
					Question: it.Question,
					Product:  it.Product,
				})
			}
			return out, nil
		}
	}

	q := s.db.WithContext(ctx).Model(&model.FAQItem{}).Where("status = ?", "ENABLED")
	if prod != "" {
		q = q.Where("product = ?", prod)
	}
	if kw != "" {
		q = q.Where("question LIKE ?", "%"+kw+"%")
	}
	var rows []model.FAQItem
	_ = q.Order("priority DESC, id ASC").Offset(offset).Limit(limit).Find(&rows).Error
	out := make([]FAQSuggestionDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, FAQSuggestionDTO{
			FAQID:    r.FAQID,
			Question: r.Question,
			Product:  r.Product,
		})
	}
	return out, nil
}

// SearchFAQ 输入框联想匹配可见 FAQ 词条。
func (s *ChatService) SearchFAQ(ctx context.Context, customerID, conversationID, pattern string, limit int) ([]FAQSuggestionDTO, error) {
	if !IsValidID(customerID) {
		return nil, errcode.IllegalParam("客户不存在")
	}
	if err := s.CheckReadable(ctx, port.ActorCustomer, customerID, conversationID); err != nil {
		return nil, err
	}
	input := strings.TrimSpace(pattern)
	if input == "" || utf8.RuneCountInString(input) > 64 {
		return []FAQSuggestionDTO{}, nil
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 10 {
		limit = 10
	}

	_, fp, _, _, _ := s.getDeps()
	if fp != nil {
		items, err := fp.SearchSuggestions(ctx, input, "", limit)
		if err == nil {
			out := make([]FAQSuggestionDTO, 0, len(items))
			for _, it := range items {
				out = append(out, FAQSuggestionDTO{
					FAQID:    it.FAQID,
					Question: it.Question,
					Product:  it.Product,
				})
			}
			return out, nil
		}
	}

	var rows []model.FAQItem
	_ = s.db.WithContext(ctx).Where("status = ?", "ENABLED").Order("priority DESC, id ASC").Find(&rows).Error
	re, reErr := regexp.Compile("(?i)" + input)
	out := make([]FAQSuggestionDTO, 0, limit)
	for _, r := range rows {
		matched := false
		if reErr == nil {
			matched = re.MatchString(r.Question)
		} else {
			matched = strings.Contains(strings.ToLower(r.Question), strings.ToLower(input))
		}
		if matched {
			out = append(out, FAQSuggestionDTO{
				FAQID:    r.FAQID,
				Question: r.Question,
				Product:  r.Product,
			})
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// FeedbackMessage 客户对普通 AI 回复评价（UP/DOWN），仅保留首次选择并同步 EvalTraceRecorder。
func (s *ChatService) FeedbackMessage(ctx context.Context, customerID, conversationID, messageID, value string) (string, error) {
	if err := s.CheckReadable(ctx, port.ActorCustomer, customerID, conversationID); err != nil {
		return "", err
	}
	value = strings.TrimSpace(value)
	if value != "UP" && value != "DOWN" {
		return "", errcode.IllegalParam("评价只能选择 UP 或 DOWN")
	}

	var saved string
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var msg model.IMMessage
		if err := LockForUpdate(tx).Where("message_id = ?", messageID).First(&msg).Error; err != nil {
			return errcode.IllegalParam("只能评价本会话的智能助手消息")
		}
		if msg.ConversationID != conversationID || msg.SenderType != SenderAI {
			return errcode.IllegalParam("只能评价本会话的智能助手消息")
		}
		if msg.MessageType == MsgTypeWelcome || msg.MessageType == MsgTypeCard {
			return errcode.IllegalParam("欢迎语和卡片消息不支持评价")
		}
		if FAQIDFromContentJSON(msg.ContentJSON) != "" {
			return errcode.IllegalParam("FAQ 回复请使用原有评价入口")
		}

		obj := make(map[string]any)
		if err := json.Unmarshal([]byte(msg.ContentJSON), &obj); err != nil {
			obj["text"] = msg.ContentJSON
		}
		if existing, ok := obj["feedback"].(string); ok && (existing == "UP" || existing == "DOWN") {
			saved = existing
			return nil
		}
		obj["feedback"] = value
		updatedBytes, _ := json.Marshal(obj)
		saved = value
		return tx.Model(&model.IMMessage{}).Where("id = ?", msg.ID).Update("content_json", string(updatedBytes)).Error
	})
	if err != nil {
		return "", err
	}

	_, _, _, _, rec := s.getDeps()
	if rec != nil {
		_ = rec.UpdateFeedbackByAIMessage(ctx, messageID, saved)
	}
	return saved, nil
}

// FeedbackFAQ 客户对关联 FAQ 的 AI 回复评价（支持重复提交覆盖）并同步 EvalTraceRecorder。
func (s *ChatService) FeedbackFAQ(ctx context.Context, customerID, messageID string, helpful bool) error {
	if !IsValidID(customerID) {
		return errcode.IllegalParam("客户不存在")
	}
	if !IsValidID(messageID) {
		return errcode.IllegalParam("消息不存在")
	}

	var msg model.IMMessage
	if err := s.db.WithContext(ctx).Where("message_id = ?", messageID).First(&msg).Error; err != nil {
		return errcode.IllegalParam("消息不存在")
	}
	if msg.SenderType != SenderAI {
		return errcode.IllegalParam("只能评价智能客服的回复")
	}
	if err := s.CheckReadable(ctx, port.ActorCustomer, customerID, msg.ConversationID); err != nil {
		return err
	}
	faqID := FAQIDFromContentJSON(msg.ContentJSON)
	if faqID == "" {
		return errcode.IllegalParam("这条回复没有关联问题")
	}

	choice := "DOWN"
	var helpfulInt int8
	if helpful {
		choice = "UP"
		helpfulInt = 1
	}

	_, fp, _, _, rec := s.getDeps()
	if fp != nil {
		_ = fp.RecordFeedback(ctx, customerID, messageID, faqID, helpful)
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if fp == nil {
			var existingFB model.FAQFeedback
			if err := tx.Where("message_id = ? AND customer_id = ?", messageID, customerID).First(&existingFB).Error; err == nil {
				_ = tx.Model(&model.FAQFeedback{}).Where("id = ?", existingFB.ID).Update("helpful", helpfulInt).Error
			} else {
				_ = tx.Create(&model.FAQFeedback{
					FeedbackID: ids.NewID(),
					FAQID:      faqID,
					MessageID:  messageID,
					CustomerID: customerID,
					Helpful:    helpfulInt,
					CreatedAt:  time.Now(),
				}).Error
			}
		}

		var lockedMsg model.IMMessage
		if err := LockForUpdate(tx).Where("id = ?", msg.ID).First(&lockedMsg).Error; err != nil {
			return err
		}
		obj := make(map[string]any)
		if err := json.Unmarshal([]byte(lockedMsg.ContentJSON), &obj); err != nil {
			obj["text"] = lockedMsg.ContentJSON
		}
		obj["feedback"] = choice
		b, _ := json.Marshal(obj)
		return tx.Model(&model.IMMessage{}).Where("id = ?", lockedMsg.ID).Update("content_json", string(b)).Error
	})
	if err != nil {
		return err
	}

	if rec != nil {
		_ = rec.UpdateFeedbackByAIMessage(ctx, messageID, choice)
	}
	return nil
}

// CheckReadable 校验客户或坐席对指定大会话是否具备读取权限。
func (s *ChatService) CheckReadable(ctx context.Context, actorType, actorID, conversationID string) error {
	_, err := s.requireReadable(ctx, actorType, actorID, conversationID)
	return err
}

func (s *ChatService) requireReadable(ctx context.Context, actorType, actorID, conversationID string) (*model.IMConversation, error) {
	conversationID = strings.TrimSpace(conversationID)
	if !IsValidID(conversationID) {
		return nil, errcode.IllegalParam("会话不存在")
	}
	var conv model.IMConversation
	if err := s.db.WithContext(ctx).Where("conversation_id = ?", conversationID).First(&conv).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("会话不存在")
		}
		return nil, err
	}
	if actorType == port.ActorCustomer {
		if conv.CustomerID != actorID {
			return nil, errcode.Forbidden("没有会话权限")
		}
		return &conv, nil
	}
	if actorType == port.ActorStaff {
		human := s.findOpenSession(s.db.WithContext(ctx), conversationID, KindHuman, time.Now())
		if human != nil && (human.Mode == ModeQueueing || human.Mode == ModeHumanAgent) {
			return &conv, nil
		}
		var member model.IMConversationMember
		if err := s.db.WithContext(ctx).
			Where("conversation_id = ? AND actor_type = ? AND actor_id = ?", conversationID, port.ActorStaff, actorID).
			First(&member).Error; err == nil {
			return &conv, nil
		}
	}
	return nil, errcode.Forbidden("没有会话权限")
}

func (s *ChatService) assertCanReadNotes(ctx context.Context, staffID, conversationID string) error {
	human := s.findOpenSession(s.db.WithContext(ctx), conversationID, KindHuman, time.Now())
	if human != nil && (human.Mode == ModeQueueing || human.Mode == ModeHumanAgent) {
		return nil
	}
	var member model.IMConversationMember
	if err := s.db.WithContext(ctx).
		Where("conversation_id = ? AND actor_type = ? AND actor_id = ?", conversationID, port.ActorStaff, staffID).
		First(&member).Error; err == nil {
		return nil
	}
	return errcode.Forbidden("没有备注权限")
}

func (s *ChatService) excludeStaffHiddenNotices(q *gorm.DB) *gorm.DB {
	hiddenJSONs := []string{
		EncodeContentJSON(ContentPayloadOptions{Text: NoticeRequeue}),
		EncodeContentJSON(ContentPayloadOptions{Text: NoticeBusy}),
	}
	return q.Where("NOT (sender_type = ? AND content_json IN ?)", SenderSystem, hiddenJSONs)
}

func audienceForSession(sess *model.IMSession) string {
	if sess.Mode == ModeHumanAgent {
		return ws.AudienceCustomerAssigned
	}
	if sess.Mode == ModeQueueing {
		return ws.AudienceCustomerAllStaff
	}
	return ws.AudienceCustomer
}

func (s *ChatService) buildConversationDTO(ctx context.Context, conv model.IMConversation, sess model.IMSession, viewerType, viewerID string) ConversationDTO {
	return s.buildConversationDTOTx(s.db.WithContext(ctx), conv, sess, viewerType, viewerID)
}

func (s *ChatService) buildConversationDTOTx(db *gorm.DB, conv model.IMConversation, sess model.IMSession, viewerType, viewerID string) ConversationDTO {
	var latest model.IMMessage
	var latestPreview string
	if err := db.Where("conversation_id = ?", conv.ConversationID).Order("seq DESC").First(&latest).Error; err == nil {
		latestPreview = Abbreviate(PlainTextFromContentJSON(latest.ContentJSON))
	}

	title := "咨询记录"
	var firstCust model.IMMessage
	if err := db.Where("conversation_id = ? AND sender_type = ?", conv.ConversationID, SenderCustomer).
		Order("seq ASC").First(&firstCust).Error; err == nil {
		if t := Abbreviate(PlainTextFromContentJSON(firstCust.ContentJSON)); t != "" {
			title = t
		}
	}

	var selfRead, peerRead int64
	if viewerType != "" && viewerID != "" {
		var selfMem model.IMConversationMember
		if err := db.Where("conversation_id = ? AND actor_type = ? AND actor_id = ?", conv.ConversationID, viewerType, viewerID).
			First(&selfMem).Error; err == nil {
			selfRead = selfMem.LastReadSeq
		}
		if viewerType == port.ActorStaff {
			var peerMem model.IMConversationMember
			if err := db.Where("conversation_id = ? AND actor_type = ? AND actor_id = ?", conv.ConversationID, port.ActorCustomer, conv.CustomerID).
				First(&peerMem).Error; err == nil {
				peerRead = peerMem.LastReadSeq
			}
		} else if sess.AssignedStaffID != nil && *sess.AssignedStaffID != "" {
			var peerMem model.IMConversationMember
			if err := db.Where("conversation_id = ? AND actor_type = ? AND actor_id = ?", conv.ConversationID, port.ActorStaff, *sess.AssignedStaffID).
				First(&peerMem).Error; err == nil {
				peerRead = peerMem.LastReadSeq
			}
		}
	}

	lastSeq := conv.NextSeq - 1
	if lastSeq < 0 {
		lastSeq = 0
	}
	return ConversationDTO{
		ConversationID:   conv.ConversationID,
		SessionID:        sess.SessionID,
		SessionKind:      sess.SessionKind,
		SessionExpiresAt: sess.ExpiresAt.UnixMilli(),
		CustomerID:       conv.CustomerID,
		Mode:             sess.Mode,
		AssignedStaffID:  sess.AssignedStaffID,
		LastSeq:          lastSeq,
		SelfReadSeq:      selfRead,
		PeerReadSeq:      peerRead,
		Title:            title,
		Preview:          latestPreview,
		CreatedAt:        conv.CreatedAt.UnixMilli(),
		UpdatedAt:        conv.UpdatedAt.UnixMilli(),
	}
}

func (s *ChatService) buildSingleAdminConversationDTOTx(db *gorm.DB, conv model.IMConversation, sess model.IMSession, staffID string) AdminConversationDTO {
	base := s.buildConversationDTOTx(db, conv, sess, port.ActorStaff, staffID)
	var assignedName *string
	if sess.AssignedStaffID != nil && *sess.AssignedStaffID != "" {
		var u model.AdminUser
		if err := db.Where("user_id = ?", *sess.AssignedStaffID).First(&u).Error; err == nil {
			name := strings.TrimSpace(u.Nickname)
			if name == "" {
				name = u.Email
			}
			assignedName = &name
		}
	}

	var custPreview string
	var latestCustSeq, latestCustAt int64
	var latestCust model.IMMessage
	if err := db.Where("conversation_id = ? AND sender_type = ?", conv.ConversationID, SenderCustomer).
		Order("seq DESC").First(&latestCust).Error; err == nil {
		custPreview = customerPreviewOfMessage(latestCust)
		latestCustSeq = latestCust.Seq
		latestCustAt = latestCust.CreatedAt.UnixMilli()
	}

	var unread int64
	_ = db.Model(&model.IMMessage{}).
		Where("conversation_id = ? AND sender_type = ? AND seq > ?", conv.ConversationID, SenderCustomer, base.SelfReadSeq).
		Count(&unread).Error

	return AdminConversationDTO{
		ConversationID:    base.ConversationID,
		SessionID:         base.SessionID,
		SessionKind:       base.SessionKind,
		SessionExpiresAt:  base.SessionExpiresAt,
		CustomerID:        base.CustomerID,
		Mode:              base.Mode,
		AssignedStaffID:   base.AssignedStaffID,
		AssignedStaffName: assignedName,
		LastSeq:           base.LastSeq,
		SelfReadSeq:       base.SelfReadSeq,
		PeerReadSeq:       base.PeerReadSeq,
		Title:             base.Title,
		Preview:           base.Preview,
		CustomerPreview:   custPreview,
		LatestCustomerSeq: latestCustSeq,
		LatestCustomerAt:  latestCustAt,
		UnreadCount:       int(unread),
		CreatedAt:         base.CreatedAt,
		UpdatedAt:         base.UpdatedAt,
	}
}

func (s *ChatService) assembleAdminConversationDTO(
	conv model.IMConversation,
	sess model.IMSession,
	staffID string,
	staffNames map[string]string,
	memberReadMap map[string]int64,
	latestMsg model.IMMessage,
	firstCustMsg model.IMMessage,
	latestCustMsg model.IMMessage,
	unreadCount int,
) AdminConversationDTO {
	var preview string
	if latestMsg.ID != 0 || latestMsg.MessageID != "" {
		preview = Abbreviate(PlainTextFromContentJSON(latestMsg.ContentJSON))
	}
	title := "咨询记录"
	if firstCustMsg.ID != 0 || firstCustMsg.MessageID != "" {
		if t := Abbreviate(PlainTextFromContentJSON(firstCustMsg.ContentJSON)); t != "" {
			title = t
		}
	}
	var assignedName *string
	if sess.AssignedStaffID != nil && *sess.AssignedStaffID != "" {
		if name, ok := staffNames[*sess.AssignedStaffID]; ok && name != "" {
			n := name
			assignedName = &n
		}
	}
	selfRead := memberReadMap[conv.ConversationID+":"+port.ActorStaff+":"+staffID]
	peerRead := memberReadMap[conv.ConversationID+":"+port.ActorCustomer+":"+conv.CustomerID]

	var custPreview string
	var latestCustSeq, latestCustAt int64
	if latestCustMsg.ID != 0 || latestCustMsg.MessageID != "" {
		custPreview = customerPreviewOfMessage(latestCustMsg)
		latestCustSeq = latestCustMsg.Seq
		latestCustAt = latestCustMsg.CreatedAt.UnixMilli()
	}
	lastSeq := conv.NextSeq - 1
	if lastSeq < 0 {
		lastSeq = 0
	}

	return AdminConversationDTO{
		ConversationID:    conv.ConversationID,
		SessionID:         sess.SessionID,
		SessionKind:       sess.SessionKind,
		SessionExpiresAt:  sess.ExpiresAt.UnixMilli(),
		CustomerID:        conv.CustomerID,
		Mode:              sess.Mode,
		AssignedStaffID:   sess.AssignedStaffID,
		AssignedStaffName: assignedName,
		LastSeq:           lastSeq,
		SelfReadSeq:       selfRead,
		PeerReadSeq:       peerRead,
		Title:             title,
		Preview:           preview,
		CustomerPreview:   custPreview,
		LatestCustomerSeq: latestCustSeq,
		LatestCustomerAt:  latestCustAt,
		UnreadCount:       unreadCount,
		CreatedAt:         conv.CreatedAt.UnixMilli(),
		UpdatedAt:         conv.UpdatedAt.UnixMilli(),
	}
}

func customerPreviewOfMessage(m model.IMMessage) string {
	text := Abbreviate(PlainTextFromContentJSON(m.ContentJSON))
	if text != "" {
		return text
	}
	wire := ParseMessageWire(m)
	if len(wire.Attachments) > 0 {
		parts := make([]string, 0, len(wire.Attachments))
		for _, a := range wire.Attachments {
			if strings.HasPrefix(a.Mime, "image/") {
				parts = append(parts, "[图片]")
			} else {
				parts = append(parts, "[视频]")
			}
		}
		return strings.Join(parts, " ")
	}
	if m.MessageType == MsgTypeImage {
		return "[图片]"
	}
	if m.MessageType == MsgTypeVideo {
		return "[视频]"
	}
	return ""
}
