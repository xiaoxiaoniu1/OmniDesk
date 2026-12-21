package im

import (
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

// WsTicketDTO 对应客户端与管理端 /ws-ticket 接口响应。
type WsTicketDTO struct {
	Ticket    string `json:"ticket"`
	ExpiresAt int64  `json:"expires_at"`
	WSPath    string `json:"ws_path"`
}

// ConversationDTO 对应客户侧大会话视图响应。
type ConversationDTO struct {
	ConversationID   string  `json:"conversation_id"`
	SessionID        string  `json:"session_id"`
	SessionKind      string  `json:"session_kind"`
	SessionExpiresAt int64   `json:"session_expires_at"`
	CustomerID       string  `json:"customer_id"`
	Mode             string  `json:"mode"`
	AssignedStaffID  *string `json:"assigned_staff_id"`
	LastSeq          int64   `json:"last_seq"`
	SelfReadSeq      int64   `json:"self_read_seq"`
	PeerReadSeq      int64   `json:"peer_read_seq"`
	Title            string  `json:"title"`
	Preview          string  `json:"preview"`
	CreatedAt        int64   `json:"created_at"`
	UpdatedAt        int64   `json:"updated_at"`
}

// AdminConversationDTO 对应管理端坐席工作台会话卡片响应。
type AdminConversationDTO struct {
	ConversationID    string  `json:"conversation_id"`
	SessionID         string  `json:"session_id"`
	SessionKind       string  `json:"session_kind"`
	SessionExpiresAt  int64   `json:"session_expires_at"`
	CustomerID        string  `json:"customer_id"`
	Mode              string  `json:"mode"`
	AssignedStaffID   *string `json:"assigned_staff_id"`
	AssignedStaffName *string `json:"assigned_staff_name"`
	LastSeq           int64   `json:"last_seq"`
	SelfReadSeq       int64   `json:"self_read_seq"`
	PeerReadSeq       int64   `json:"peer_read_seq"`
	Title             string  `json:"title"`
	Preview           string  `json:"preview"`
	CustomerPreview   string  `json:"customer_preview"`
	LatestCustomerSeq int64   `json:"latest_customer_seq"`
	LatestCustomerAt  int64   `json:"latest_customer_at"`
	UnreadCount       int     `json:"unread_count"`
	CreatedAt         int64   `json:"created_at"`
	UpdatedAt         int64   `json:"updated_at"`
}

// MessageDTO 对应客户与坐席消息历史查询响应。
type MessageDTO struct {
	MessageID          string              `json:"message_id"`
	ConversationID     string              `json:"conversation_id"`
	SessionID          string              `json:"session_id"`
	Seq                int64               `json:"seq"`
	SenderType         string              `json:"sender_type"`
	SenderID           string              `json:"sender_id"`
	ClientMsgID        *string             `json:"client_msg_id"`
	SourceGenerationID *string             `json:"source_generation_id"`
	MessageType        string              `json:"message_type"`
	URL                *string             `json:"url"`
	Content            string              `json:"content"`
	AIReplyStatus      *string             `json:"ai_reply_status"`
	Feedback           *string             `json:"feedback"`
	Attachments        []ws.AttachmentWire `json:"attachments"`
	Detail             *string             `json:"detail"`
	Sources            []ws.SourceWire     `json:"sources"`
	Card               *ws.CardWire        `json:"card"`
	FAQID              *string             `json:"faq_id"`
	ServerTime         int64               `json:"server_time"`
}

// MessageDTOFromWire 将内部协议结构转为 HTTP MessageDTO（保证空切片序列化为 [] 而非 null）。
func MessageDTOFromWire(w ws.MessageWire) MessageDTO {
	atts := w.Attachments
	if atts == nil {
		atts = []ws.AttachmentWire{}
	}
	srcs := w.Sources
	if srcs == nil {
		srcs = []ws.SourceWire{}
	}
	return MessageDTO{
		MessageID:          w.MessageID,
		ConversationID:     w.ConversationID,
		SessionID:          w.SessionID,
		Seq:                w.Seq,
		SenderType:         w.SenderType,
		SenderID:           w.SenderID,
		ClientMsgID:        w.ClientMsgID,
		SourceGenerationID: w.SourceGenerationID,
		MessageType:        w.MessageType,
		URL:                w.URL,
		Content:            w.Content,
		AIReplyStatus:      w.AIReplyStatus,
		Feedback:           w.Feedback,
		Attachments:        atts,
		Detail:             w.Detail,
		Sources:            srcs,
		Card:               w.Card,
		FAQID:              w.FAQID,
		ServerTime:         w.ServerTime,
	}
}

// NoteDTO 对应坐席内部备注响应。
type NoteDTO struct {
	NoteID         string `json:"note_id"`
	ConversationID string `json:"conversation_id"`
	SessionID      string `json:"session_id"`
	StaffID        string `json:"staff_id"`
	Content        string `json:"content"`
	ServerTime     int64  `json:"server_time"`
}

// FAQSuggestionDTO 对应常驻快捷条与输入联想词条响应。
type FAQSuggestionDTO struct {
	FAQID    string `json:"faq_id"`
	Question string `json:"question"`
	Product  string `json:"product"`
}

// AttachmentUploadDTO 对应浏览器直传凭证响应。
type AttachmentUploadDTO struct {
	ID        string `json:"id"`
	Key       string `json:"key"`
	Token     string `json:"token"`
	UploadURL string `json:"uploadUrl"`
}

// AttachmentDTO 对应已完成核验的附件响应。
type AttachmentDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
}

// ConsultationListItemDTO 对应管理端咨询列表（大会话维度）响应。
type ConsultationListItemDTO struct {
	ConsultationID      string `json:"consultation_id"`
	UserID              string `json:"user_id"`
	Username            string `json:"username"`
	Nickname            string `json:"nickname"`
	SessionCount        int    `json:"session_count"`
	LastCustomerMessage string `json:"last_customer_message"`
	LastReplyMessage    string `json:"last_reply_message"`
	LastReplySenderType string `json:"last_reply_sender_type"`
	UpdatedAt           int64  `json:"updated_at"`
}

// SessionListItemDTO 对应管理端人工会话与 AI 会话列表（小会话维度）响应。
type SessionListItemDTO struct {
	SessionID           string `json:"session_id"`
	ConsultationID      string `json:"consultation_id"`
	UserID              string `json:"user_id"`
	Username            string `json:"username"`
	Nickname            string `json:"nickname"`
	Mode                string `json:"mode"`
	Status              string `json:"status"`
	LastCustomerMessage string `json:"last_customer_message"`
	LastReplyMessage    string `json:"last_reply_message"`
	LastReplySenderType string `json:"last_reply_sender_type"`
	UpdatedAt           int64  `json:"updated_at"`
}

// StaffConfigDTO 对应管理端客服人员配置响应。
type StaffConfigDTO struct {
	StaffID    string `json:"staff_id"`
	Nickname   string `json:"nickname"`
	Email      string `json:"email"`
	Priority   int    `json:"priority"`
	Capacity   int    `json:"capacity"`
	SkillGroup string `json:"skill_group"`
	Enabled    bool   `json:"enabled"`
}

// StaffConfigSaveInput 表示保存客服配置的入参。
type StaffConfigSaveInput struct {
	Nickname   string `json:"nickname"`
	Priority   *int   `json:"priority"`
	Capacity   *int   `json:"capacity"`
	SkillGroup string `json:"skill_group"`
	Enabled    *bool  `json:"enabled"`
}

// StaffOverviewDTO 对应管理端在线坐席概览响应。
type StaffOverviewDTO struct {
	StaffID     string `json:"staff_id"`
	Nickname    string `json:"nickname"`
	Email       string `json:"email"`
	Status      string `json:"status"`
	Online      bool   `json:"online"`
	ActiveCount int    `json:"active_count"`
	Capacity    int    `json:"capacity"`
	Assignable  bool   `json:"assignable"`
}

// StaffStatusDTO 对应管理端坐席状态读写响应。
type StaffStatusDTO struct {
	StaffID string `json:"staff_id"`
	Status  string `json:"status"`
}
