package im

import (
	"context"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

func (s *ChatService) resolveWelcomeMessage(ctx context.Context) string {
	sysCfg := s.deps().sysCfg
	if sysCfg != nil {
		if msg := strings.TrimSpace(sysCfg.GetWelcomeMessage(ctx)); msg != "" {
			return msg
		}
	}
	var cfgRow model.IMWelcomeConfig
	if err := s.db.WithContext(ctx).Where("config_key IN ?", []string{"DEFAULT", "welcome"}).First(&cfgRow).Error; err == nil {
		if cfgRow.WelcomeMessage != nil && strings.TrimSpace(*cfgRow.WelcomeMessage) != "" {
			return strings.TrimSpace(*cfgRow.WelcomeMessage)
		}
	}
	return DefaultWelcomeMessage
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

	db := s.db.WithContext(ctx)
	open, err := loadOpenSessions(db, conv.ConversationID, time.Now())
	if err != nil {
		return nil, err
	}
	if active := open.active(); active != nil && len(open.expired) == 0 {
		return customerView(db, *conv, *active)
	}

	// 配置和推荐端口可能另取数据库连接，全部在行锁外调用。
	welcome := s.resolveWelcomeMessage(ctx)
	items := s.loadWelcomeFAQSuggestions(ctx)
	ttl := s.dialogTTL(ctx, KindAgent)
	var dto *ConversationDTO
	err = s.transact(ctx, conv.ConversationID, func(t *conversationTx) error {
		active := t.active()
		if active == nil {
			agent, err := t.createSession(KindAgent, ModeAIAgent, ttl)
			if err != nil {
				return err
			}
			if err := t.welcome(agent, welcome, items); err != nil {
				return err
			}
			active = agent
		}
		view, err := customerView(t.db, t.conv, *active)
		dto = view
		return err
	})
	if err != nil {
		return nil, err
	}
	return dto, nil
}

func (t *conversationTx) welcome(sess *model.IMSession, text string, items []ws.CardItemWire) error {
	msg := model.IMMessage{SenderType: SenderAI, SenderID: AISenderID, MessageType: MsgTypeWelcome}
	if _, err := t.appendMessage(sess, msg, ContentPayloadOptions{Text: text}, ws.AudienceCustomer); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	msg.MessageType = MsgTypeCard
	_, err := t.appendMessage(sess, msg, ContentPayloadOptions{
		Text: "您可以先看看以下常见问题：", Card: &ws.CardWire{Type: "faq_list", Items: items},
	}, ws.AudienceCustomer)
	return err
}
