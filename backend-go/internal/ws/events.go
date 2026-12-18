package ws

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
)

// WebSocket 客户端上行命令与服务端实时推送事件类型常量。
const (
	EventMessageSend              = "message.send"
	EventFAQSelect                = "faq.select"
	EventStaffNoteAdd             = "staff.note.add"
	EventConversationSync         = "conversation.sync"
	EventConversationRead         = "conversation.read"
	EventMessageDeliveryAck       = "message.delivery_ack"
	EventMessageCreated           = "message.created"
	EventMessageAccepted          = "message.accepted"
	EventConversationUpdated      = "conversation.updated"
	EventStaffNoteCreated         = "staff.note.created"
	EventConversationSyncComplete = "conversation.sync.complete"
	EventMessageDelivery          = "message.delivery"
	EventAIMessageDelta           = "ai.message.delta"
	EventAIMessageFinish          = "ai.message.finish"
	EventAIReplyRequested         = "ai.reply.requested"
	EventError                    = "error"
)

// Outbox 事件投递受众范围枚举。
const (
	AudienceCustomer         = "CUSTOMER"
	AudienceAssigned         = "ASSIGNED"
	AudienceCustomerAssigned = "CUSTOMER_ASSIGNED"
	AudienceCustomerAllStaff = "CUSTOMER_ALL_STAFF"
)

// ConsumedTicket 表示握手阶段原子消费后的一次性连接票据信息。
type ConsumedTicket struct {
	ActorType       string `json:"actor_type"`
	ActorID         string `json:"actor_id"`
	AuthRef         string `json:"auth_ref"`
	AuthExpiresAtMs int64  `json:"auth_expires_at"`
}

// TicketConsumer 抽象一次性 WebSocket 票据消费能力，由 im.TicketService 实现。
type TicketConsumer interface {
	ConsumeTicket(ctx context.Context, ticket string) (*ConsumedTicket, error)
}

// CommandHandler 抽象 WebSocket 命令处理业务端口，由 im.ChatService 实现。
type CommandHandler interface {
	SendMessage(ctx context.Context, actorType, actorID, conversationID, clientMsgID, content string, attachmentIDs []string) (*MessageWire, error)
	SelectFAQ(ctx context.Context, actorType, actorID, conversationID, clientMsgID, faqID string) (*MessageWire, error)
	AddNote(ctx context.Context, staffID, conversationID, content, originSessionID string) (*NoteWire, error)
	Sync(ctx context.Context, actorType, actorID, conversationID string, lastReceivedSeq int64, limit int) (*SyncPage, error)
	MarkRead(ctx context.Context, actorType, actorID, conversationID string, readSeq int64) (int64, error)
	AckDelivered(ctx context.Context, connSessionID, actorType, actorID, conversationID string, deliveredSeq int64) (int64, error)
}

// SyncPage 表示一次分页同步返回的历史消息批与当前大会话水位。
type SyncPage struct {
	Watermark int64         `json:"watermark"`
	Messages  []MessageWire `json:"messages"`
}

// AttachmentWire 表示消息附件协议结构。
type AttachmentWire struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
}

// SourceWire 表示知识引用来源协议结构。
type SourceWire struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// CardItemWire 表示 FAQ 卡片词条协议结构。
type CardItemWire struct {
	FAQID    string `json:"faq_id"`
	Question string `json:"question"`
	Product  string `json:"product,omitempty"`
}

// WorkOrderCardItemWire 表示工单卡片条目协议结构。
type WorkOrderCardItemWire struct {
	WorkOrderID  int64  `json:"work_order_id,omitempty"`
	TicketNo     string `json:"ticket_no,omitempty"`
	Domain       string `json:"domain,omitempty"`
	SceneCode    string `json:"scene_code,omitempty"`
	SceneName    string `json:"scene_name,omitempty"`
	Status       string `json:"status,omitempty"`
	StatusName   string `json:"status_name,omitempty"`
	TitleSummary string `json:"title_summary,omitempty"`
	Progress     string `json:"progress,omitempty"`
	CreatedAt    string `json:"created_at,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	FinishedAt   string `json:"finished_at,omitempty"`
	Result       string `json:"result,omitempty"`
}

// CardWire 表示会话内交互卡片协议结构（faq_list / human_handoff / work_order）。
type CardWire struct {
	Type        string                  `json:"type"`
	Title       string                  `json:"title,omitempty"`
	Description string                  `json:"description,omitempty"`
	ActionText  string                  `json:"action_text,omitempty"`
	Items       []CardItemWire          `json:"items"`
	WorkOrders  []WorkOrderCardItemWire `json:"work_orders,omitempty"`
}

// MessageWire 表示跨 WS 与 HTTP 共用的消息视图模型。
type MessageWire struct {
	MessageID          string           `json:"message_id"`
	ConversationID     string           `json:"conversation_id"`
	SessionID          string           `json:"session_id,omitempty"`
	Seq                int64            `json:"seq"`
	SenderType         string           `json:"sender_type"`
	SenderID           string           `json:"sender_id"`
	ClientMsgID        *string          `json:"client_msg_id,omitempty"`
	SourceGenerationID *string          `json:"source_generation_id,omitempty"`
	TurnGenerationID   *string          `json:"-"` // 仅在 message.accepted 回执中作为 generation_id 返回
	MessageType        string           `json:"message_type"`
	URL                *string          `json:"url,omitempty"`
	Content            string           `json:"content"`
	AIReplyStatus      *string          `json:"ai_reply_status,omitempty"`
	Feedback           *string          `json:"feedback,omitempty"`
	Attachments        []AttachmentWire `json:"attachments"`
	Detail             *string          `json:"detail,omitempty"`
	Sources            []SourceWire     `json:"sources"`
	Card               *CardWire        `json:"card,omitempty"`
	FAQID              *string          `json:"faq_id,omitempty"`
	ServerTime         int64            `json:"server_time"`
}

// ConversationWire 表示 conversation.updated 推送所需的会话字段。
type ConversationWire struct {
	ConversationID  string  `json:"conversation_id"`
	SessionID       string  `json:"session_id,omitempty"`
	CustomerID      string  `json:"customer_id"`
	Mode            string  `json:"mode"`
	AssignedStaffID *string `json:"assigned_staff_id,omitempty"`
}

// NoteWire 表示坐席内部备注模型。
type NoteWire struct {
	NoteID         string `json:"note_id"`
	ConversationID string `json:"conversation_id"`
	SessionID      string `json:"session_id"`
	StaffID        string `json:"staff_id"`
	Content        string `json:"content"`
	ServerTime     int64  `json:"server_time"`
}

// EventEnvelope 表示 WebSocket 顶层协议信封。
type EventEnvelope struct {
	Type           string         `json:"type"`
	RequestID      string         `json:"request_id,omitempty"`
	ConversationID string         `json:"conversation_id,omitempty"`
	EventID        string         `json:"event_id,omitempty"`
	Payload        map[string]any `json:"payload"`
}

// OutboxStoredPayload 表示落在 im_outbox.payload_json 中的路由+事件包装结构。
type OutboxStoredPayload struct {
	Audience        string          `json:"audience"`
	CustomerID      string          `json:"customer_id"`
	AssignedStaffID string          `json:"assigned_staff_id,omitempty"`
	Seq             *int64          `json:"seq,omitempty"`
	SkipSessionID   string          `json:"skip_session_id,omitempty"`
	Event           json.RawMessage `json:"event"`
}

// Envelope 构造统一的外层事件信封。
func Envelope(eventType, requestID, conversationID string, payload map[string]any) EventEnvelope {
	if payload == nil {
		payload = map[string]any{}
	}
	return EventEnvelope{
		Type:           eventType,
		RequestID:      requestID,
		ConversationID: conversationID,
		Payload:        payload,
	}
}

// MarshalJSON 将 EventEnvelope 编码为 JSON 字节切片。
func (e EventEnvelope) Marshal() []byte {
	b, _ := json.Marshal(e)
	return b
}

// WithNewEventID 填充随机 32 位十六进制 event_id。
func (e EventEnvelope) WithNewEventID() EventEnvelope {
	e.EventID = ids.NewID()
	return e
}

// WithEventID 指定确定的 event_id（如 Outbox 表主键列）。
func (e EventEnvelope) WithEventID(eventID string) EventEnvelope {
	e.EventID = eventID
	return e
}

// BuildMessageCreated 构造 message.created 事件信封（不含 event_id，Outbox 投递或 Sync 补齐时注入）。
func BuildMessageCreated(msg MessageWire) EventEnvelope {
	attachments := msg.Attachments
	if attachments == nil {
		attachments = []AttachmentWire{}
	}
	payload := map[string]any{
		"message_id":   msg.MessageID,
		"seq":          msg.Seq,
		"sender_type":  msg.SenderType,
		"sender_id":    msg.SenderID,
		"message_type": msg.MessageType,
		"content":      msg.Content,
		"attachments":  attachments,
		"server_time":  msg.ServerTime,
	}
	if msg.ClientMsgID != nil && *msg.ClientMsgID != "" {
		payload["client_msg_id"] = *msg.ClientMsgID
	}
	if msg.SourceGenerationID != nil && *msg.SourceGenerationID != "" {
		payload["source_generation_id"] = *msg.SourceGenerationID
	}
	if msg.URL != nil && *msg.URL != "" {
		payload["url"] = *msg.URL
	}
	if msg.AIReplyStatus != nil && *msg.AIReplyStatus != "" {
		payload["ai_reply_status"] = *msg.AIReplyStatus
	}
	if msg.Feedback != nil && *msg.Feedback != "" {
		payload["feedback"] = *msg.Feedback
	}
	if msg.Detail != nil && strings.TrimSpace(*msg.Detail) != "" {
		payload["detail"] = *msg.Detail
	}
	if msg.FAQID != nil && *msg.FAQID != "" {
		payload["faq_id"] = *msg.FAQID
	}
	if len(msg.Sources) > 0 {
		payload["sources"] = msg.Sources
	}
	if msg.Card != nil {
		cardItems := msg.Card.Items
		if cardItems == nil {
			cardItems = []CardItemWire{}
		}
		cardMap := map[string]any{
			"type":  msg.Card.Type,
			"items": cardItems,
		}
		if strings.TrimSpace(msg.Card.Title) != "" {
			cardMap["title"] = msg.Card.Title
		}
		if strings.TrimSpace(msg.Card.Description) != "" {
			cardMap["description"] = msg.Card.Description
		}
		if strings.TrimSpace(msg.Card.ActionText) != "" {
			cardMap["action_text"] = msg.Card.ActionText
		}
		if len(msg.Card.WorkOrders) > 0 {
			cardMap["work_orders"] = msg.Card.WorkOrders
		}
		payload["card"] = cardMap
	}
	if msg.SessionID != "" {
		payload["session_id"] = msg.SessionID
	}
	return Envelope(EventMessageCreated, "", msg.ConversationID, payload)
}

// BuildConversationUpdated 构造 conversation.updated 事件信封。
func BuildConversationUpdated(conv ConversationWire) EventEnvelope {
	payload := map[string]any{
		"mode":        conv.Mode,
		"customer_id": conv.CustomerID,
	}
	if conv.SessionID != "" {
		payload["session_id"] = conv.SessionID
	}
	if conv.AssignedStaffID != nil && *conv.AssignedStaffID != "" {
		payload["assigned_staff_id"] = *conv.AssignedStaffID
	}
	return Envelope(EventConversationUpdated, "", conv.ConversationID, payload)
}

// BuildStaffNoteCreated 构造 staff.note.created 事件信封。
func BuildStaffNoteCreated(note NoteWire) EventEnvelope {
	payload := map[string]any{
		"note_id":     note.NoteID,
		"staff_id":    note.StaffID,
		"content":     note.Content,
		"server_time": note.ServerTime,
	}
	return Envelope(EventStaffNoteCreated, "", note.ConversationID, payload)
}

// BuildMessageAccepted 构造事务提交后的 message.accepted 命令回执。
func BuildMessageAccepted(requestID string, msg MessageWire) EventEnvelope {
	payload := map[string]any{
		"message_id":  msg.MessageID,
		"seq":         msg.Seq,
		"server_time": msg.ServerTime,
	}
	if msg.ClientMsgID != nil {
		payload["client_msg_id"] = *msg.ClientMsgID
	}
	if msg.TurnGenerationID != nil && *msg.TurnGenerationID != "" {
		payload["generation_id"] = *msg.TurnGenerationID
	}
	return Envelope(EventMessageAccepted, requestID, msg.ConversationID, payload).WithNewEventID()
}

// BuildSyncComplete 构造 conversation.sync.complete 事件信封。
func BuildSyncComplete(requestID, conversationID string, watermark, syncedSeq int64, hasMore bool) EventEnvelope {
	payload := map[string]any{
		"watermark":  watermark,
		"synced_seq": syncedSeq,
		"has_more":   hasMore,
	}
	return Envelope(EventConversationSyncComplete, requestID, conversationID, payload).WithNewEventID()
}

// BuildError 构造 error 事件信封。
func BuildError(requestID, conversationID, code, msg string) EventEnvelope {
	payload := map[string]any{
		"code": code,
		"msg":  msg,
	}
	return Envelope(EventError, requestID, conversationID, payload).WithNewEventID()
}

// BuildAIMessageDelta 构造流式 AI 思考与回复增量帧（不占 seq）。
func BuildAIMessageDelta(conversationID, generationID string, chunkSeq int32, reasoning, text string) EventEnvelope {
	payload := map[string]any{
		"generation_id": generationID,
		"chunk_seq":     chunkSeq,
		"text":          text,
	}
	if reasoning != "" {
		payload["reasoning"] = reasoning
	}
	return Envelope(EventAIMessageDelta, "", conversationID, payload).WithNewEventID()
}

// BuildAIMessageFinish 构造 AI 回复完成事件信封。
func BuildAIMessageFinish(conversationID, generationID, messageID string, seq int64) EventEnvelope {
	payload := map[string]any{
		"generation_id": generationID,
		"message_id":    messageID,
		"seq":           seq,
	}
	return Envelope(EventAIMessageFinish, "", conversationID, payload)
}

// BuildAIReplyRequested 构造触发异步 AI 回复的 Outbox 内部事件信封。
func BuildAIReplyRequested(conversationID, userMessageID, generationID string) EventEnvelope {
	payload := map[string]any{
		"user_message_id": userMessageID,
		"generation_id":   generationID,
	}
	return Envelope(EventAIReplyRequested, "", conversationID, payload)
}

// BuildCursor 构造已读（conversation.read）或送达（message.delivery）游标事件。
func BuildCursor(eventType, requestID, conversationID, field string, seq int64, actorType string) EventEnvelope {
	payload := map[string]any{
		field:        seq,
		"actor_type": actorType,
	}
	return Envelope(eventType, requestID, conversationID, payload).WithNewEventID()
}

// BuildOutboxPayload 将事件信封及目标受众信息序列化为 im_outbox.payload_json 字符串。
func BuildOutboxPayload(audience, customerID, assignedStaffID string, seq *int64, skipSessionID string, event EventEnvelope) string {
	eventRaw, _ := json.Marshal(event)
	stored := OutboxStoredPayload{
		Audience:        audience,
		CustomerID:      customerID,
		AssignedStaffID: assignedStaffID,
		Seq:             seq,
		SkipSessionID:   skipSessionID,
		Event:           eventRaw,
	}
	b, _ := json.Marshal(stored)
	return string(b)
}

// ParseOutboxPayload 解析 im_outbox.payload_json 并注入表上的 event_id 生成最终下发帧。
func ParseOutboxPayload(eventID, payloadJSON string) (*OutboxStoredPayload, string, []byte, error) {
	var stored OutboxStoredPayload
	if err := json.Unmarshal([]byte(payloadJSON), &stored); err != nil {
		return nil, "", nil, err
	}
	var env map[string]any
	if err := json.Unmarshal(stored.Event, &env); err != nil {
		return nil, "", nil, err
	}
	if eventID != "" {
		env["event_id"] = eventID
	}
	convID, _ := env["conversation_id"].(string)
	frame, err := json.Marshal(env)
	if err != nil {
		return nil, "", nil, err
	}
	return &stored, convID, frame, nil
}
