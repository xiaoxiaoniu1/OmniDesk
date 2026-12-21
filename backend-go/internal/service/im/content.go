package im

import (
	"encoding/json"
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
)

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
