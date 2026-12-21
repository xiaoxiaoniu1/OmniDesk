package im

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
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
