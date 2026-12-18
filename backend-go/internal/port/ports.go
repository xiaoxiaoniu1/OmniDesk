package port

import (
	"context"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
)

// ActorType 标识连接或操作者角色。
const (
	ActorCustomer = "CUSTOMER"
	ActorStaff    = "STAFF"
)

// AdminIdentity 后台登录态上下文。
type AdminIdentity struct {
	UserID   string
	Email    string
	Nickname string
	Avatar   string
	Access   string
}

// CustomerIdentity 客户登录态上下文。
type CustomerIdentity struct {
	UserID   string
	Username string
	Nickname string
}

// AuthVerifier 供 HTTP 拦截器与 WebSocket 网关复核短令牌有效性。
type AuthVerifier interface {
	VerifyAdminAccessToken(ctx context.Context, accessToken string) (*AdminIdentity, error)
	VerifyCustomerAccessToken(ctx context.Context, accessToken string) (*CustomerIdentity, error)
}

// SysConfigReader 供 IM 会话服务读取后台配置的欢迎语与会话生命周期时长。
type SysConfigReader interface {
	GetWelcomeMessage(ctx context.Context) string
	GetDialogTTLHours(ctx context.Context) (agentHours int, humanHours int)
}

// PromptReader 供 AI 回复与评测模块读取当前生效的系统提示词与版本号。
type PromptReader interface {
	ActivePrompts(ctx context.Context) (contents map[string]string, revisions map[string]string, err error)
}

// AudienceDelivery 描述一条需要推送到在线 WebSocket 连接的事件。
type AudienceDelivery struct {
	EventID         string
	Audience        string // CUSTOMER, ASSIGNED, CUSTOMER_ASSIGNED, CUSTOMER_ALL_STAFF
	ConversationID  string
	CustomerID      string
	AssignedStaffID string
	SkipSessionID   string
	FrameJSON       []byte
}

// RealtimePort 隔离业务/Outbox 与底层 WebSocket 连接池。
type RealtimePort interface {
	DeliverToAudience(ctx context.Context, delivery AudienceDelivery) error
	PushToCustomer(ctx context.Context, customerID string, frameJSON []byte) error
	IsStaffOnline(ctx context.Context, staffID string) bool
	OnlineStaffIDs(ctx context.Context) []string
}

// OutboxPublisher 事务提交后即时唤醒 Outbox -> Kafka / 本地投递协程。
type OutboxPublisher interface {
	Notify(eventIDs ...string)
}

// FAQMatchDecision 表示客户提问在 Go 进程内 FAQ 引擎的匹配决策。
type FAQMatchDecision struct {
	DirectHit       bool
	MatchedFAQ      *FAQItemDetail
	MatchType       string // EXACT, CACHE, BM25, SEMANTIC, MISS
	Score           float64
	Confidence      float64
	BridgeCandidates []*aiv1.FaqBridgeCandidate
}

type FAQItemDetail struct {
	FAQID         string
	Product       string
	Question      string
	AnswerShort   string
	AnswerDetail  string
	SourceURL     string
	SourceArticle string
}

type FAQSuggestionItem struct {
	FAQID    string `json:"faqId"`
	Question string `json:"question"`
	Product  string `json:"product"`
}

// FAQPort 供 IM 会话、评测和定时任务调用纯 Go FAQ 检索引擎。
type FAQPort interface {
	MatchQuestion(ctx context.Context, conversationID, customerID, question, product string) (*FAQMatchDecision, error)
	GetEnabledByID(ctx context.Context, faqID string) (*FAQItemDetail, error)
	Suggestions(ctx context.Context, product string, limit int) ([]FAQSuggestionItem, error)
	SearchSuggestions(ctx context.Context, query, product string, limit int) ([]FAQSuggestionItem, error)
	RecordFeedback(ctx context.Context, customerID, messageID, faqID string, helpful bool) error
	RefreshIndexIfChanged(ctx context.Context, force bool) error
}

// IMHandoffPort 供 HTTP 接口与 Python Agent gRPC 工具回调触发会话转人工。
type IMHandoffPort interface {
	TransferToHuman(ctx context.Context, conversationID, customerID, reason string) (mode string, err error)
}

// EvalTraceRecorder 记录线上问答 Trace 并关联客户点赞/点踩反馈。
type EvalTraceRecorder interface {
	RecordTrace(ctx context.Context, record EvalTraceInput) error
	UpdateFeedbackByAIMessage(ctx context.Context, aiMessageID, feedback string) error
}

type EvalTraceInput struct {
	ConversationID    string
	SessionID         string
	UserMessageID     string
	AIMessageID       string
	UserQuestion      string
	Channel           string
	MatchedFAQID      string
	FAQMatchType      string
	FAQBridged        bool
	AnswerText        string
	AnswerStatus      string
	PromptRevisions   map[string]string
	ElapsedMs         int64
	ProtoTrace        *aiv1.TraceSnapshot
}

// AiEnginePort 屏蔽底层 AI 引擎实现细节：
// - 当前路线 A 注入 adapter/pygrpc（通过 gRPC 调用 Python LangGraph + PGVector + RAGAS）；
// - 未来路线 B 可直接注入原生 Go（如 Eino + pgvector-go）实现而无需改动任何网关或业务代码。
type AiEnginePort interface {
	Health(ctx context.Context) (*aiv1.HealthResponse, error)
	StreamAgentReply(ctx context.Context, req *aiv1.AgentReplyRequest, onEvent func(*aiv1.AgentReplyEvent) error) error
	ListKnowledgeDocuments(ctx context.Context, req *aiv1.ListKnowledgeDocumentsRequest) (*aiv1.ListKnowledgeDocumentsResponse, error)
	GetKnowledgeDocument(ctx context.Context, key string) (*aiv1.KnowledgeDocumentDetail, error)
	SaveKnowledgeDocument(ctx context.Context, req *aiv1.SaveKnowledgeDocumentRequest) (*aiv1.KnowledgeDocumentDetail, error)
	TriggerKnowledgeRefresh(ctx context.Context, key string, forceFull bool) (*aiv1.KnowledgeRefreshStatus, error)
	GetKnowledgeRefreshStatus(ctx context.Context) (*aiv1.KnowledgeRefreshStatus, error)
	SearchKnowledge(ctx context.Context, req *aiv1.SearchKnowledgeRequest) (*aiv1.SearchKnowledgeResponse, error)
	ScoreRagBatch(ctx context.Context, req *aiv1.ScoreRagBatchRequest) (*aiv1.ScoreRagBatchResponse, error)
}

// ScheduleHandler 定义可被动态定时任务系统统一注册和管理的内置任务脚本。
type ScheduleHandler interface {
	ScriptCode() string
	DisplayName() string
	DefaultCron() string
	DefaultDescription() string
	Execute(ctx context.Context) (string, error)
}
