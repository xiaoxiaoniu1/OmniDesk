package im

import (
	"context"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

const sessionBatchSize = 500

// ConsultService 提供管理端在线咨询目录只读查询（咨询大会话列表、人工小会话列表、AI 助手小会话列表）。
type ConsultService struct {
	db *gorm.DB
}

// NewConsultService 创建管理端在线咨询目录服务。
func NewConsultService(db *gorm.DB) *ConsultService {
	return &ConsultService{db: db}
}

// ListConsultations 按大会话维度返回客户信息、小会话总数、最新客户提问与最新非欢迎语/卡片回复。
func (s *ConsultService) ListConsultations(ctx context.Context) ([]ConsultationListItemDTO, error) {
	var convs []model.IMConversation
	if err := s.db.WithContext(ctx).Order("updated_at DESC, id DESC").Find(&convs).Error; err != nil {
		return nil, err
	}
	if len(convs) == 0 {
		return []ConsultationListItemDTO{}, nil
	}

	convIDs := make([]string, 0, len(convs))
	custIDs := make([]string, 0, len(convs))
	for _, c := range convs {
		convIDs = append(convIDs, c.ConversationID)
		custIDs = append(custIDs, c.CustomerID)
	}

	custMap := s.loadCustomerUsers(ctx, custIDs)

	type countRow struct {
		ConversationID string `gorm:"column:conversation_id"`
		SessionCount   int    `gorm:"column:session_count"`
	}
	var counts []countRow
	_ = s.db.WithContext(ctx).Model(&model.IMSession{}).
		Select("conversation_id, COUNT(*) AS session_count").
		Where("conversation_id IN ?", convIDs).
		Group("conversation_id").
		Scan(&counts).Error
	countMap := make(map[string]int, len(counts))
	for _, r := range counts {
		countMap[r.ConversationID] = r.SessionCount
	}

	var msgs []model.IMMessage
	_ = s.db.WithContext(ctx).
		Where("conversation_id IN ?", convIDs).
		Order("seq ASC").
		Find(&msgs).Error

	latestCustomer := make(map[string]model.IMMessage, len(convs))
	latestReply := make(map[string]model.IMMessage, len(convs))
	for _, m := range msgs {
		if m.SenderType == SenderCustomer {
			latestCustomer[m.ConversationID] = m
		} else if (m.SenderType == SenderStaff || m.SenderType == SenderAI) &&
			m.MessageType != MsgTypeWelcome && m.MessageType != MsgTypeCard {
			latestReply[m.ConversationID] = m
		}
	}

	out := make([]ConsultationListItemDTO, 0, len(convs))
	for _, c := range convs {
		u := custMap[c.CustomerID]
		var lastCustText, lastReplyText, lastReplySender string
		if cm, ok := latestCustomer[c.ConversationID]; ok {
			lastCustText = ExtractPreview(cm.ContentJSON, cm.MessageType, SenderCustomer)
		}
		if rm, ok := latestReply[c.ConversationID]; ok {
			lastReplyText = ExtractPreview(rm.ContentJSON, rm.MessageType, rm.SenderType)
			if lastReplyText != "" {
				lastReplySender = rm.SenderType
			}
		}
		out = append(out, ConsultationListItemDTO{
			ConsultationID:      c.ConversationID,
			UserID:              c.CustomerID,
			Username:            u.Username,
			Nickname:            u.Nickname,
			SessionCount:        countMap[c.ConversationID],
			LastCustomerMessage: lastCustText,
			LastReplyMessage:    lastReplyText,
			LastReplySenderType: lastReplySender,
			UpdatedAt:           c.UpdatedAt.UnixMilli(),
		})
	}
	return out, nil
}

// ListHumanSessions 返回全部人工小会话列表（HUMAN）。
func (s *ConsultService) ListHumanSessions(ctx context.Context) ([]SessionListItemDTO, error) {
	return s.listSessionsByKind(ctx, KindHuman)
}

// ListAISessions 返回全部智能助手小会话列表（AGENT）。
func (s *ConsultService) ListAISessions(ctx context.Context) ([]SessionListItemDTO, error) {
	return s.listSessionsByKind(ctx, KindAgent)
}

func (s *ConsultService) listSessionsByKind(ctx context.Context, kind string) ([]SessionListItemDTO, error) {
	var sessions []model.IMSession
	if err := s.db.WithContext(ctx).
		Where("session_kind = ?", kind).
		Order("updated_at DESC, id DESC").
		Find(&sessions).Error; err != nil {
		return nil, err
	}
	if len(sessions) == 0 {
		return []SessionListItemDTO{}, nil
	}

	sessIDs := make([]string, 0, len(sessions))
	custIDs := make([]string, 0, len(sessions))
	for _, sess := range sessions {
		sessIDs = append(sessIDs, sess.SessionID)
		custIDs = append(custIDs, sess.CustomerID)
	}
	custMap := s.loadCustomerUsers(ctx, custIDs)

	latestCustomer := make(map[string]model.IMMessage, len(sessions))
	latestReply := make(map[string]model.IMMessage, len(sessions))

	for start := 0; start < len(sessIDs); start += sessionBatchSize {
		end := start + sessionBatchSize
		if end > len(sessIDs) {
			end = len(sessIDs)
		}
		batch := sessIDs[start:end]
		var msgs []model.IMMessage
		_ = s.db.WithContext(ctx).Where("session_id IN ?", batch).Order("seq ASC").Find(&msgs).Error
		for _, m := range msgs {
			if m.SenderType == SenderCustomer {
				latestCustomer[m.SessionID] = m
			} else if (m.SenderType == SenderStaff || m.SenderType == SenderAI) &&
				m.MessageType != MsgTypeWelcome && m.MessageType != MsgTypeCard {
				latestReply[m.SessionID] = m
			}
		}
	}

	out := make([]SessionListItemDTO, 0, len(sessions))
	for _, sess := range sessions {
		u := custMap[sess.CustomerID]
		var lastCustText, lastReplyText, lastReplySender string
		if cm, ok := latestCustomer[sess.SessionID]; ok {
			lastCustText = ExtractPreview(cm.ContentJSON, cm.MessageType, SenderCustomer)
		}
		if rm, ok := latestReply[sess.SessionID]; ok {
			lastReplyText = ExtractPreview(rm.ContentJSON, rm.MessageType, rm.SenderType)
			if lastReplyText != "" {
				lastReplySender = rm.SenderType
			}
		}
		out = append(out, SessionListItemDTO{
			SessionID:           sess.SessionID,
			ConsultationID:      sess.ConversationID,
			UserID:              sess.CustomerID,
			Username:            u.Username,
			Nickname:            u.Nickname,
			Mode:                sess.Mode,
			Status:              sess.Status,
			LastCustomerMessage: lastCustText,
			LastReplyMessage:    lastReplyText,
			LastReplySenderType: lastReplySender,
			UpdatedAt:           sess.UpdatedAt.UnixMilli(),
		})
	}
	return out, nil
}

func (s *ConsultService) loadCustomerUsers(ctx context.Context, userIDs []string) map[string]model.CustomerUser {
	res := make(map[string]model.CustomerUser, len(userIDs))
	if len(userIDs) == 0 {
		return res
	}
	var users []model.CustomerUser
	_ = s.db.WithContext(ctx).Where("user_id IN ?", userIDs).Find(&users).Error
	for _, u := range users {
		res[u.UserID] = u
	}
	return res
}
