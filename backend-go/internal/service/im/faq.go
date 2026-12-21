package im

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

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
	if err := validateMessageIDs(conversationID, clientMsgID); err != nil {
		return nil, err
	}
	if !IsValidID(faqID) {
		return nil, errcode.IllegalParam("问题已更新，请重新选择")
	}

	if err := s.CheckReadable(ctx, actorType, actorID, conversationID); err != nil {
		return nil, err
	}

	faqDetail, err := s.lookupEnabledFAQ(ctx, faqID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if faqDetail == nil || strings.TrimSpace(faqDetail.Question) == "" || strings.TrimSpace(faqDetail.AnswerShort) == "" {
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

	var outAIMsgID string
	outUserMsg, err := s.submit(ctx, actorType, actorID, conversationID, clientMsgID, func(t *conversationTx, sess *model.IMSession) (*ws.MessageWire, error) {
		if sess.SessionKind != KindAgent || sess.Mode != ModeAIAgent {
			return nil, errcode.IllegalParam("当前是人工会话，不能点击 FAQ")
		}
		user, err := t.appendMessage(sess, model.IMMessage{
			SenderType: SenderCustomer, SenderID: actorID, ClientMsgID: &clientMsgID, MessageType: MsgTypeText,
		}, ContentPayloadOptions{Text: question}, ws.AudienceCustomer)
		if err != nil {
			return nil, err
		}
		genID := ids.NewID()
		reply, err := t.appendMessage(sess, model.IMMessage{
			SenderType: SenderAI, SenderID: AISenderID, SourceGenerationID: &genID, MessageType: MsgTypeText,
		}, ContentPayloadOptions{Text: faqDetail.AnswerShort, FAQID: faqDetail.FAQID, Detail: faqDetail.AnswerDetail, Sources: sources}, ws.AudienceCustomer)
		if err != nil {
			return nil, err
		}
		sess.CurrentGenerationID = nil
		user.TurnGenerationID = &genID
		outAIMsgID = reply.MessageID
		finish := ws.BuildAIMessageFinish(conversationID, genID, reply.MessageID, reply.Seq)
		return user, t.emit(finish, ws.AudienceCustomer, "", "", nil)
	})
	if err != nil {
		return nil, err
	}
	if rec := s.deps().evalRecorder; rec != nil && outAIMsgID != "" {
		reportFailure("record FAQ trace", rec.RecordTrace(ctx, port.EvalTraceInput{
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
		}))
	}
	return outUserMsg, nil
}

func (s *ChatService) lookupEnabledFAQ(ctx context.Context, faqID string) (*port.FAQItemDetail, error) {
	fp := s.deps().faqPort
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

func (s *ChatService) loadWelcomeFAQSuggestions(ctx context.Context) []ws.CardItemWire {
	limit := s.faqSuggestionsLimit()
	if fp := s.deps().faqPort; fp != nil {
		if items, err := fp.Suggestions(ctx, "", limit); err == nil && len(items) > 0 {
			out := make([]ws.CardItemWire, len(items))
			for i, v := range items {
				out[i] = ws.CardItemWire(v)
			}
			return out
		}
	}
	var out []ws.CardItemWire
	err := s.suggestionQuery(ctx).Limit(limit).Find(&out).Error
	reportFailure("load welcome FAQ", err)
	return out
}

func (s *ChatService) suggestionQuery(ctx context.Context) *gorm.DB {
	return s.db.WithContext(ctx).Model(&model.FAQItem{}).Select("faq_id, question, product").
		Where("status = ?", "ENABLED").Order("priority DESC, id ASC")
}

func suggestions(items []port.FAQSuggestionItem) []FAQSuggestionDTO {
	out := make([]FAQSuggestionDTO, len(items))
	for i, item := range items {
		out[i] = FAQSuggestionDTO(item)
	}
	return out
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

	if fp := s.deps().faqPort; fp != nil && offset == 0 {
		var items []port.FAQSuggestionItem
		var err error
		if kw == "" {
			items, err = fp.Suggestions(ctx, prod, limit)
		} else {
			items, err = fp.SearchSuggestions(ctx, kw, prod, limit)
		}
		if err == nil {
			return suggestions(items), nil
		}
	}
	q := s.suggestionQuery(ctx)
	if prod != "" {
		q = q.Where("product = ?", prod)
	}
	if kw != "" {
		q = q.Where("question LIKE ?", "%"+kw+"%")
	}
	var out []FAQSuggestionDTO
	err := q.Offset(offset).Limit(limit).Find(&out).Error
	return out, err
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

	if fp := s.deps().faqPort; fp != nil {
		if items, err := fp.SearchSuggestions(ctx, input, "", limit); err == nil {
			return suggestions(items), nil
		}
	}
	// 保留无检索端口时的正则联想语义，按优先级逐条读取，取满即停。
	re, err := regexp.Compile("(?i)" + input)
	if err != nil {
		re = regexp.MustCompile("(?i)" + regexp.QuoteMeta(input))
	}
	db := s.suggestionQuery(ctx)
	rows, err := db.Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]FAQSuggestionDTO, 0, limit)
	for len(out) < limit && rows.Next() {
		var item FAQSuggestionDTO
		if err := rows.Scan(&item.FAQID, &item.Question, &item.Product); err != nil {
			return nil, err
		}
		if re.MatchString(item.Question) {
			out = append(out, item)
		}
	}
	return out, rows.Err()
}
