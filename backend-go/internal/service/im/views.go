package im

import (
	"context"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
)

// 工作台和接管回执使用同一投影。只读每个会话的首问、末条消息和最近提问，
// 未读数由数据库按坐席游标统计，避免将整段 content_json 历史载入内存。
type conversationSummary struct {
	model.IMConversation
	FirstText, LatestText      string
	CustomerRead, StaffRead    int64
	CustomerText, CustomerType string
	CustomerSeq                int64
	CustomerAt                 time.Time
	Unread                     int
}

func summaries(db *gorm.DB, staffID string, admin bool) *gorm.DB {
	fields := `c.*, customer.last_read_seq AS customer_read, staff.last_read_seq AS staff_read,
		(SELECT m.content_json FROM im_message m WHERE m.conversation_id = c.conversation_id
		 AND m.sender_type = 'CUSTOMER' ORDER BY m.seq LIMIT 1) AS first_text,
		(SELECT m.content_json FROM im_message m WHERE m.conversation_id = c.conversation_id
		 ORDER BY m.seq DESC LIMIT 1) AS latest_text`
	q := db.Table("im_conversation AS c").
		Joins(`LEFT JOIN im_conversation_member customer ON customer.conversation_id = c.conversation_id
			AND customer.actor_type = ? AND customer.actor_id = c.customer_id`, SenderCustomer).
		Joins(`LEFT JOIN im_conversation_member staff ON staff.conversation_id = c.conversation_id
			AND staff.actor_type = ? AND staff.actor_id = ?`, SenderStaff, staffID)
	if admin {
		fields += `, last_q.content_json AS customer_text, last_q.message_type AS customer_type,
			last_q.seq AS customer_seq, last_q.created_at AS customer_at,
			(SELECT COUNT(*) FROM im_message m WHERE m.conversation_id = c.conversation_id
			 AND m.sender_type = 'CUSTOMER' AND m.seq > COALESCE(staff.last_read_seq,0)) AS unread`
		q = q.Joins(`LEFT JOIN im_message last_q ON last_q.id = (
			SELECT m.id FROM im_message m WHERE m.conversation_id = c.conversation_id
			AND m.sender_type = ? ORDER BY m.seq DESC LIMIT 1)`, SenderCustomer)
	}
	return q.Select(fields)
}

func (v conversationSummary) customer(sess model.IMSession) ConversationDTO {
	title := Abbreviate(PlainTextFromContentJSON(v.FirstText))
	if title == "" {
		title = "咨询记录"
	}
	return ConversationDTO{
		ConversationID: v.ConversationID, SessionID: sess.SessionID, SessionKind: sess.SessionKind,
		SessionExpiresAt: sess.ExpiresAt.UnixMilli(), CustomerID: v.CustomerID, Mode: sess.Mode,
		AssignedStaffID: sess.AssignedStaffID, LastSeq: max(0, v.NextSeq-1), SelfReadSeq: v.CustomerRead, PeerReadSeq: v.StaffRead,
		Title: title, Preview: Abbreviate(PlainTextFromContentJSON(v.LatestText)),
		CreatedAt: v.CreatedAt.UnixMilli(), UpdatedAt: v.UpdatedAt.UnixMilli(),
	}
}

func (v conversationSummary) admin(sess model.IMSession, name string) AdminConversationDTO {
	base := v.customer(sess)
	dto := AdminConversationDTO{
		ConversationID: base.ConversationID, SessionID: base.SessionID, SessionKind: base.SessionKind,
		SessionExpiresAt: base.SessionExpiresAt, CustomerID: base.CustomerID, Mode: base.Mode,
		AssignedStaffID: base.AssignedStaffID, LastSeq: base.LastSeq, SelfReadSeq: v.StaffRead, PeerReadSeq: v.CustomerRead,
		Title: base.Title, Preview: base.Preview, LatestCustomerSeq: v.CustomerSeq, UnreadCount: v.Unread,
		CreatedAt: base.CreatedAt, UpdatedAt: base.UpdatedAt,
	}
	if name != "" {
		dto.AssignedStaffName = &name
	}
	if v.CustomerSeq > 0 {
		dto.LatestCustomerAt = v.CustomerAt.UnixMilli()
		dto.CustomerPreview = customerPreviewOfMessage(model.IMMessage{ContentJSON: v.CustomerText, MessageType: v.CustomerType})
	}
	return dto
}

func customerView(db *gorm.DB, conv model.IMConversation, sess model.IMSession) (*ConversationDTO, error) {
	var summary conversationSummary
	if err := summaries(db, staffIDOf(&sess), false).Where("c.conversation_id = ?", conv.ConversationID).Take(&summary).Error; err != nil {
		return nil, err
	}
	// 新消息已写入，next_seq 在事务尾部统一提交。
	if conv.NextSeq > summary.NextSeq {
		summary.IMConversation = conv
	}
	dto := summary.customer(sess)
	return &dto, nil
}

func (t *conversationTx) adminView(staffID string) (*AdminConversationDTO, error) {
	var summary conversationSummary
	if err := summaries(t.db, staffID, true).Where("c.conversation_id = ?", t.conv.ConversationID).Take(&summary).Error; err != nil {
		return nil, err
	}
	summary.IMConversation = t.conv
	name, err := staffName(t.db, staffIDOf(t.human))
	if err != nil {
		return nil, err
	}
	dto := summary.admin(*t.human, name)
	return &dto, nil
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

	var rows []conversationSummary
	db := s.db.WithContext(ctx)
	if err := summaries(db, staffID, true).Where("c.conversation_id IN ?", chosenOrder).Find(&rows).Error; err != nil {
		return nil, err
	}
	byID := make(map[string]conversationSummary, len(rows))
	var assigned []string
	for _, row := range rows {
		byID[row.ConversationID] = row
		sess := chosenMap[row.ConversationID]
		if id := staffIDOf(&sess); id != "" {
			assigned = append(assigned, id)
		}
	}
	names := make(map[string]string, len(assigned))
	if len(assigned) > 0 {
		var users []model.AdminUser
		if err := db.Select("user_id, nickname, email").Where("user_id IN ?", assigned).Find(&users).Error; err != nil {
			return nil, err
		}
		for _, u := range users {
			names[u.UserID] = displayName(u)
		}
	}
	result := make([]AdminConversationDTO, 0, len(rows))
	for _, id := range chosenOrder {
		if v, ok := byID[id]; ok {
			sess := chosenMap[id]
			result = append(result, v.admin(sess, names[staffIDOf(&sess)]))
		}
	}
	return result, nil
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
