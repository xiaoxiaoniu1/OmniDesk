package im

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 会话种类、模式、状态、发送者与消息类型协议枚举常量。
const (
	KindAgent = "AGENT"
	KindHuman = "HUMAN"

	ModeAIAgent    = "AI_AGENT"
	ModeQueueing   = "QUEUEING"
	ModeHumanAgent = "HUMAN_AGENT"
	ModeClosed     = "CLOSED"

	StatusOpen  = "OPEN"
	StatusEnded = "ENDED"

	SenderCustomer = "CUSTOMER"
	SenderStaff    = "STAFF"
	SenderAI       = "AI"
	SenderSystem   = "SYSTEM"

	AISenderID     = "ai"
	SystemSenderID = "system"

	MsgTypeText    = "TEXT"
	MsgTypeImage   = "IMAGE"
	MsgTypeVideo   = "VIDEO"
	MsgTypeMedia   = "MEDIA"
	MsgTypeSystem  = "SYSTEM"
	MsgTypeWelcome = "WELCOME"
	MsgTypeCard    = "CARD"

	StaffStatusAvailable = "AVAILABLE"
	StaffStatusAway      = "AWAY"
	StaffStatusBusy      = "BUSY"
	StaffStatusOffline   = "OFFLINE"

	DefaultStaffCapacity = 5
	DefaultStaffPriority = 1
	DefaultAgentTTLHours = 13
	DefaultHumanTTLHours = 24

	DefaultWelcomeMessage = "您好，欢迎使用飞书智能客服！我可以为您解答飞书消息沟通、云文档协作、日历与视频会议、多维表格、审批流程等产品使用与账号配置问题。请直接输入您的问题或点击下方常见问题，如需人工协助也可随时转接人工客服。"

	NoticeTransfer = "正在为您转接人工客服，请稍候"
	NoticeRequeue  = "当前客服已将会话转回排队，请稍候"
	NoticeBusy     = "当前咨询量较大，客服会在稍后接入，您也可以先把问题留言在这里"
	NoticeHanded   = "会话已转交给其他客服"
	NoticeClosed   = "本次会话已结束"
)

var (
	validIDRe        = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	validClientMsgRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	citationRe       = regexp.MustCompile(`\[资料\s*(\d+(?:\s*[,，、]\s*\d+)*)\s*](?:\(https?://[^\s)]*\))?`)
	pendingCiteRe    = regexp.MustCompile(`\[(?:资(?:料\s*\d*(?:\s*[,，、]\s*\d*)*)?)?$`)
)

// NoticeClaimed 生成坐席接入系统提示文案。
func NoticeClaimed(staffName string) string {
	name := strings.TrimSpace(staffName)
	if name == "" {
		return "客服已接入"
	}
	return "客服 " + name + " 接入"
}

// IsHiddenFromStaff 判断系统消息是否为仅客户可见（坐席拉取历史与同步时跳过）。
func IsHiddenFromStaff(text string) bool {
	return text == NoticeRequeue || text == NoticeBusy
}

// IsValidID 校验业务标识非空且不含危险字符。
func IsValidID(id string) bool {
	return validIDRe.MatchString(strings.TrimSpace(id))
}

// IsValidClientMsgID 校验客户端消息幂等号（8~64 位字母数字下划线连字符）。
func IsValidClientMsgID(id string) bool {
	return validClientMsgRe.MatchString(strings.TrimSpace(id))
}

// RequireText 校验并裁剪非空文本，按 Unicode 码点数限制最大长度。
func RequireText(raw string, maxRunes int) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errcode.IllegalParam("消息不能为空")
	}
	if maxRunes <= 0 {
		maxRunes = 4000
	}
	if utf8.RuneCountInString(trimmed) > maxRunes {
		return "", errcode.IllegalParam("消息过长")
	}
	return trimmed, nil
}

// WithoutCitations 移除正文中的 [资料 N] 引用标记；流式输出时一并隐藏末尾半截标记。
func WithoutCitations(text string, streaming bool) string {
	if text == "" {
		return ""
	}
	cleaned := citationRe.ReplaceAllString(text, "")
	if streaming {
		cleaned = pendingCiteRe.ReplaceAllString(cleaned, "")
	}
	return cleaned
}

// NormalizeCardType 将 gRPC 或内部卡片类型归一为前端识别的 faq_list / human_handoff / work_order。
func NormalizeCardType(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "HANDOFF", "HUMAN_HANDOFF":
		return "human_handoff"
	case "FAQ_SUGGEST", "FAQ_LIST":
		return "faq_list"
	case "WORK_ORDER":
		return "work_order"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// LockForUpdate 在支持行锁的数据库（MySQL）上追加 FOR UPDATE 子句，在内存 SQLite 单测中自动降级以避免语法报错。
func LockForUpdate(tx *gorm.DB) *gorm.DB {
	if tx != nil && tx.Dialector != nil && tx.Dialector.Name() != "sqlite" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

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

// ContentPayloadOptions 描述落入 im_message.content_json 的完整消息载荷结构。
type ContentPayloadOptions struct {
	Text          string
	FAQID         string
	Detail        string
	Sources       []ws.SourceWire
	Card          *ws.CardWire
	Attachments   []ws.AttachmentWire
	AIReplyStatus string
	ElapsedMs     int64
	UsedSourceIDs []string
}

// EncodeContentJSON 将消息正文及引用来源、卡片、附件等元数据序列化为持久化 JSON 字符串。
func EncodeContentJSON(opts ContentPayloadOptions) string {
	body := map[string]any{
		"text": opts.Text,
	}
	if strings.TrimSpace(opts.FAQID) != "" {
		body["faq_id"] = strings.TrimSpace(opts.FAQID)
	}
	if strings.TrimSpace(opts.Detail) != "" {
		body["detail"] = opts.Detail
	}
	if len(opts.Sources) > 0 {
		body["sources"] = opts.Sources
	}
	if opts.Card != nil {
		items := opts.Card.Items
		if items == nil {
			items = []ws.CardItemWire{}
		}
		cardObj := map[string]any{
			"type":  NormalizeCardType(opts.Card.Type),
			"items": items,
		}
		if strings.TrimSpace(opts.Card.Title) != "" {
			cardObj["title"] = opts.Card.Title
		}
		if strings.TrimSpace(opts.Card.Description) != "" {
			cardObj["description"] = opts.Card.Description
		}
		if strings.TrimSpace(opts.Card.ActionText) != "" {
			cardObj["action_text"] = opts.Card.ActionText
		}
		if len(opts.Card.WorkOrders) > 0 {
			cardObj["work_orders"] = opts.Card.WorkOrders
		}
		body["card"] = cardObj
	}
	if len(opts.Attachments) > 0 {
		body["attachments"] = opts.Attachments
	}
	if strings.TrimSpace(opts.AIReplyStatus) != "" {
		aiMeta := map[string]any{
			"status":     opts.AIReplyStatus,
			"elapsed_ms": opts.ElapsedMs,
		}
		if len(opts.UsedSourceIDs) > 0 {
			aiMeta["used_source_ids"] = opts.UsedSourceIDs
		}
		body["ai"] = aiMeta
	}
	b, _ := json.Marshal(body)
	return string(b)
}

// ParseMessageWire 将数据库 IMMessage 行解析为统一的 ws.MessageWire 传输结构。
func ParseMessageWire(m model.IMMessage) ws.MessageWire {
	wire := ws.MessageWire{
		MessageID:          m.MessageID,
		ConversationID:     m.ConversationID,
		SessionID:          m.SessionID,
		Seq:                m.Seq,
		SenderType:         m.SenderType,
		SenderID:           m.SenderID,
		ClientMsgID:        m.ClientMsgID,
		SourceGenerationID: m.SourceGenerationID,
		MessageType:        m.MessageType,
		URL:                m.URL,
		Attachments:        []ws.AttachmentWire{},
		Sources:            []ws.SourceWire{},
		ServerTime:         m.CreatedAt.UnixMilli(),
	}

	raw := strings.TrimSpace(m.ContentJSON)
	if raw == "" {
		return wire
	}

	var parsed struct {
		Text        *string             `json:"text"`
		FAQID       string              `json:"faq_id"`
		Detail      string              `json:"detail"`
		Feedback    string              `json:"feedback"`
		Sources     []ws.SourceWire     `json:"sources"`
		Card        *ws.CardWire        `json:"card"`
		Attachments []ws.AttachmentWire `json:"attachments"`
		AI          *struct {
			Status         string   `json:"status"`
			UsedSourceIDs  []string `json:"used_source_ids"`
			ContextSources []struct {
				ID        string `json:"id"`
				Title     string `json:"title"`
				SourceURL string `json:"source_url"`
			} `json:"context_sources"`
		} `json:"ai"`
	}

	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		// 历史非 JSON 纯文本安全回退
		wire.Content = m.ContentJSON
		return wire
	}

	if parsed.Text != nil {
		wire.Content = *parsed.Text
	} else {
		wire.Content = m.ContentJSON
	}

	if strings.TrimSpace(parsed.FAQID) != "" {
		fid := strings.TrimSpace(parsed.FAQID)
		wire.FAQID = &fid
	}
	if m.SenderType == SenderAI && wire.FAQID == nil {
		wire.Content = strings.TrimSpace(WithoutCitations(wire.Content, false))
	}
	if strings.TrimSpace(parsed.Detail) != "" {
		det := parsed.Detail
		wire.Detail = &det
	}
	if strings.TrimSpace(parsed.Feedback) != "" {
		fb := strings.TrimSpace(parsed.Feedback)
		wire.Feedback = &fb
	}
	if len(parsed.Attachments) > 0 {
		wire.Attachments = parsed.Attachments
	}
	if parsed.Card != nil {
		parsed.Card.Type = NormalizeCardType(parsed.Card.Type)
		if parsed.Card.Items == nil {
			parsed.Card.Items = []ws.CardItemWire{}
		}
		wire.Card = parsed.Card
	}
	if len(parsed.Sources) > 0 {
		for _, s := range parsed.Sources {
			if strings.TrimSpace(s.URL) != "" {
				wire.Sources = append(wire.Sources, s)
			}
		}
	}
	if parsed.AI != nil {
		if strings.TrimSpace(parsed.AI.Status) != "" {
			st := strings.TrimSpace(parsed.AI.Status)
			wire.AIReplyStatus = &st
		}
		if len(wire.Sources) == 0 && len(parsed.AI.ContextSources) > 0 && len(parsed.AI.UsedSourceIDs) > 0 {
			usedSet := make(map[string]struct{}, len(parsed.AI.UsedSourceIDs))
			for _, id := range parsed.AI.UsedSourceIDs {
				usedSet[id] = struct{}{}
			}
			for _, cs := range parsed.AI.ContextSources {
				if _, ok := usedSet[cs.ID]; ok && strings.TrimSpace(cs.SourceURL) != "" {
					wire.Sources = append(wire.Sources, ws.SourceWire{
						Title: cs.Title,
						URL:   cs.SourceURL,
					})
					if len(wire.Sources) >= 2 {
						break
					}
				}
			}
		}
	}
	return wire
}

// PlainTextFromContentJSON 从 content_json 提取展示纯文本。
func PlainTextFromContentJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var obj struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal([]byte(raw), &obj) == nil && obj.Text != nil {
		return *obj.Text
	}
	return raw
}

// FAQIDFromContentJSON 从 content_json 提取关联的 faq_id。
func FAQIDFromContentJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var obj struct {
		FAQID string `json:"faq_id"`
	}
	if json.Unmarshal([]byte(raw), &obj) == nil {
		return strings.TrimSpace(obj.FAQID)
	}
	return ""
}

// Abbreviate 将文本压平并截断为最多 40 个 Unicode 字符摘要。
func Abbreviate(text string) string {
	flat := strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	runes := []rune(flat)
	if len(runes) <= 40 {
		return flat
	}
	return string(runes[:40])
}

// ExtractPreview 从消息记录提取咨询列表/会话列表展示摘要（纯媒体消息回退为 [图片]/[视频]/[媒体]）。
func ExtractPreview(contentJSON, messageType, senderType string) string {
	if strings.TrimSpace(contentJSON) == "" && strings.TrimSpace(messageType) == "" {
		return ""
	}
	text := PlainTextFromContentJSON(contentJSON)
	if senderType == SenderAI && FAQIDFromContentJSON(contentJSON) == "" {
		text = WithoutCitations(text, false)
	}
	text = strings.TrimSpace(text)
	if text != "" {
		return text
	}
	switch messageType {
	case MsgTypeImage:
		return "[图片]"
	case MsgTypeVideo:
		return "[视频]"
	case MsgTypeMedia:
		return "[媒体]"
	default:
		return ""
	}
}
