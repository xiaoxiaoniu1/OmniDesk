package im

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// ConsultService 提供管理端在线咨询目录只读查询（咨询大会话列表、人工小会话列表、AI 助手小会话列表）。
type ConsultService struct {
	db *gorm.DB
}

// NewConsultService 创建管理端在线咨询目录服务。
func NewConsultService(db *gorm.DB) *ConsultService {
	return &ConsultService{db: db}
}

// ListConsultations 按大会话列出用户、会话数和最后一次提问与回复。
func (s *ConsultService) ListConsultations(ctx context.Context) ([]ConsultationListItemDTO, error) {
	var rows []directoryRow
	q := s.db.WithContext(ctx).Table("im_conversation entry")
	if err := directoryQuery(q, false).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]ConsultationListItemDTO, 0, len(rows))
	for _, r := range rows {
		customer, reply, sender := r.previews()
		out = append(out, ConsultationListItemDTO{
			ConsultationID: r.ConversationID, UserID: r.CustomerID, Username: r.Username, Nickname: r.Nickname,
			SessionCount: r.SessionCount, LastCustomerMessage: customer, LastReplyMessage: reply,
			LastReplySenderType: sender, UpdatedAt: r.UpdatedAt.UnixMilli(),
		})
	}
	return out, nil
}

// ListHumanSessions 返回全部人工小会话列表。
func (s *ConsultService) ListHumanSessions(ctx context.Context) ([]SessionListItemDTO, error) {
	return s.listSessionsByKind(ctx, KindHuman)
}

// ListAISessions 返回全部智能助手小会话列表。
func (s *ConsultService) ListAISessions(ctx context.Context) ([]SessionListItemDTO, error) {
	return s.listSessionsByKind(ctx, KindAgent)
}

func (s *ConsultService) listSessionsByKind(ctx context.Context, kind string) ([]SessionListItemDTO, error) {
	var rows []directoryRow
	q := s.db.WithContext(ctx).Table("im_session entry").Where("entry.session_kind = ?", kind)
	if err := directoryQuery(q, true).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]SessionListItemDTO, 0, len(rows))
	for _, r := range rows {
		customer, reply, sender := r.previews()
		out = append(out, SessionListItemDTO{
			SessionID: r.SessionID, ConsultationID: r.ConversationID, UserID: r.CustomerID, Username: r.Username, Nickname: r.Nickname,
			Mode: r.Mode, Status: r.Status, LastCustomerMessage: customer, LastReplyMessage: reply,
			LastReplySenderType: sender, UpdatedAt: r.UpdatedAt.UnixMilli(),
		})
	}
	return out, nil
}

type directoryRow struct {
	ConversationID, SessionID, CustomerID, Username, Nickname string
	Mode, Status                                              string
	SessionCount                                              int
	UpdatedAt                                                 time.Time
	Question, QuestionType, Reply, ReplyType, ReplySender     string
}

func (r directoryRow) previews() (string, string, string) {
	question := ExtractPreview(r.Question, r.QuestionType, SenderCustomer)
	reply := ExtractPreview(r.Reply, r.ReplyType, r.ReplySender)
	if reply == "" {
		return question, "", ""
	}
	return question, reply, r.ReplySender
}

// 利用 (conversation_id, seq) 或 (session_id, seq) 倒序定位，目录每项只取两条正文。
func directoryQuery(db *gorm.DB, bySession bool) *gorm.DB {
	match := "m.conversation_id = entry.conversation_id"
	extra := "(SELECT COUNT(*) FROM im_session s WHERE s.conversation_id = entry.conversation_id) AS session_count"
	if bySession {
		match = "m.session_id = entry.session_id"
		extra = "entry.session_id, entry.mode, entry.status"
	}
	return db.Select(`entry.conversation_id, entry.customer_id, entry.updated_at, u.username, u.nickname,
			q.content_json AS question, q.message_type AS question_type,
			r.content_json AS reply, r.message_type AS reply_type, r.sender_type AS reply_sender, `+extra).
		Joins("LEFT JOIN customer_user u ON u.user_id = entry.customer_id").
		Joins("LEFT JOIN im_message q ON q.id = (SELECT m.id FROM im_message m WHERE "+match+
			" AND m.sender_type = ? ORDER BY m.seq DESC LIMIT 1)", SenderCustomer).
		Joins("LEFT JOIN im_message r ON r.id = (SELECT m.id FROM im_message m WHERE "+match+
			" AND m.sender_type IN ? AND m.message_type NOT IN ? ORDER BY m.seq DESC LIMIT 1)",
			[]string{SenderAI, SenderStaff}, []string{MsgTypeWelcome, MsgTypeCard}).
		Order("entry.updated_at DESC, entry.id DESC")
}
