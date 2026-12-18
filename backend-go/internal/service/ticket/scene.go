package ticket

import (
	"strings"
	"time"
)

// Domain 标识工单所属业务域。
type Domain string

const (
	DomainInvoice Domain = "INVOICE"
	DomainBug     Domain = "BUG"
)

// ParseDomain 解析可选的工单域筛选条件，大小写不敏感。
func ParseDomain(raw string) (Domain, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case string(DomainInvoice):
		return DomainInvoice, true
	case string(DomainBug):
		return DomainBug, true
	default:
		return "", false
	}
}

// SceneCode 标识客服工单全部 8 个业务场景。
type SceneCode string

const (
	SceneBugGeneral            SceneCode = "bug.general"
	SceneInvoiceReissue        SceneCode = "invoice.reissue"
	SceneInvoiceResend         SceneCode = "invoice.resend"
	SceneInvoiceVatSpecial     SceneCode = "invoice.vat_special"
	SceneInvoicePublicTransfer SceneCode = "invoice.public_transfer"
	SceneInvoiceHarmony        SceneCode = "invoice.harmony"
	SceneInvoiceMerge          SceneCode = "invoice.merge"
	SceneInvoiceStuck          SceneCode = "invoice.stuck"
)

// SceneMeta 描述单种工单场景的静态业务规则。
type SceneMeta struct {
	Code        SceneCode
	EnumAlias   string
	DisplayName string
	Domain      Domain
	Updatable   bool
	Cancellable bool
}

var sceneMetas = []SceneMeta{
	{
		Code:        SceneBugGeneral,
		EnumAlias:   "BUG_GENERAL",
		DisplayName: "Bug 工单",
		Domain:      DomainBug,
		Updatable:   true,
		Cancellable: true,
	},
	{
		Code:        SceneInvoiceReissue,
		EnumAlias:   "INVOICE_REISSUE",
		DisplayName: "发票重开",
		Domain:      DomainInvoice,
	},
	{
		Code:        SceneInvoiceResend,
		EnumAlias:   "INVOICE_RESEND",
		DisplayName: "发票重新发送",
		Domain:      DomainInvoice,
	},
	{
		Code:        SceneInvoiceVatSpecial,
		EnumAlias:   "INVOICE_VAT_SPECIAL",
		DisplayName: "增值税专用发票申请",
		Domain:      DomainInvoice,
	},
	{
		Code:        SceneInvoicePublicTransfer,
		EnumAlias:   "INVOICE_PUBLIC_TRANSFER",
		DisplayName: "对公转账订单开票",
		Domain:      DomainInvoice,
	},
	{
		Code:        SceneInvoiceHarmony,
		EnumAlias:   "INVOICE_HARMONY",
		DisplayName: "鸿蒙系统订单开票",
		Domain:      DomainInvoice,
	},
	{
		Code:        SceneInvoiceMerge,
		EnumAlias:   "INVOICE_MERGE",
		DisplayName: "多笔订单合并开票",
		Domain:      DomainInvoice,
	},
	{
		Code:        SceneInvoiceStuck,
		EnumAlias:   "INVOICE_STUCK",
		DisplayName: "公众号开票进度长期停留在“开票中”",
		Domain:      DomainInvoice,
	},
}

// ParseScene 精确匹配规范点分编码（如 bug.general）或大写枚举别名（如 BUG_GENERAL），拒绝前缀模糊匹配。
func ParseScene(raw string) (SceneMeta, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return SceneMeta{}, false
	}
	lower := strings.ToLower(trimmed)
	upper := strings.ToUpper(trimmed)
	for _, m := range sceneMetas {
		if string(m.Code) == lower || m.EnumAlias == upper {
			return m, true
		}
	}
	return SceneMeta{}, false
}

// AllScenes 返回全部 8 个场景元数据副本。
func AllScenes() []SceneMeta {
	out := make([]SceneMeta, len(sceneMetas))
	copy(out, sceneMetas)
	return out
}

// Status 标识工单生命周期状态。
type Status string

const (
	StatusSubmitted  Status = "SUBMITTED"
	StatusProcessing Status = "PROCESSING"
	StatusCompleted  Status = "COMPLETED"
	StatusClosed     Status = "CLOSED"
	StatusCancelled  Status = "CANCELLED"
	StatusUnknown    Status = "UNKNOWN"
)

// StatusFromDB 将数据库状态字符串归一化为枚举。
func StatusFromDB(raw string) Status {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case string(StatusSubmitted):
		return StatusSubmitted
	case string(StatusProcessing):
		return StatusProcessing
	case string(StatusCompleted):
		return StatusCompleted
	case string(StatusClosed):
		return StatusClosed
	case string(StatusCancelled):
		return StatusCancelled
	default:
		return StatusUnknown
	}
}

// ParseStatusFilter 解析后台可选状态筛选条件，忽略 UNKNOWN。
func ParseStatusFilter(raw string) (Status, bool) {
	st := StatusFromDB(raw)
	if st == StatusUnknown {
		return "", false
	}
	return st, true
}

func (s Status) ProtocolCode() string {
	switch s {
	case StatusSubmitted:
		return "submitted"
	case StatusProcessing:
		return "processing"
	case StatusCompleted:
		return "completed"
	case StatusClosed:
		return "closed"
	case StatusCancelled:
		return "cancelled"
	default:
		return "unknown"
	}
}

func (s Status) DisplayName() string {
	switch s {
	case StatusSubmitted:
		return "已提交"
	case StatusProcessing:
		return "处理中"
	case StatusCompleted:
		return "已完成"
	case StatusClosed:
		return "已关闭"
	case StatusCancelled:
		return "已取消"
	default:
		return "未知状态"
	}
}

func (s Status) IsEditable() bool {
	return s == StatusSubmitted || s == StatusProcessing
}

func (s Status) IsCancellable() bool {
	return s == StatusSubmitted || s == StatusProcessing
}

func (s Status) IsTerminalClosed() bool {
	return s == StatusCompleted || s == StatusClosed
}

// ActorContext 描述发起工单操作的可信调用方上下文。
type ActorContext struct {
	CustomerID      string
	ConversationID  string
	SessionID       string
	GenerationID    string
	SourceMessageID string
}

// FieldError 描述单个校验失败字段与原因。
type FieldError struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// SummaryItem 描述返回给工具或查询接口的脱敏工单摘要。
type SummaryItem struct {
	WorkOrderID  int64  `json:"workOrderId"`
	TicketNo     string `json:"ticketNo"`
	Domain       string `json:"domain"`
	SceneCode    string `json:"sceneCode"`
	SceneName    string `json:"sceneName"`
	TitleSummary string `json:"titleSummary"`
	ModuleName   string `json:"moduleName,omitempty"`
	Status       string `json:"status"`
	StatusName   string `json:"statusName,omitempty"`
	Progress     string `json:"progress"`
	Result       string `json:"result"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
	FinishedAt   string `json:"finishedAt,omitempty"`
}

// CreateResult 描述创建或更新工单的结构化结果。
type CreateResult struct {
	OK            bool         `json:"ok"`
	Status        string       `json:"status"` // CREATED, UPDATED, DUPLICATE, VALIDATION_ERROR, FORBIDDEN, NOT_FOUND, CLOSED
	ErrorCode     string       `json:"errorCode,omitempty"`
	Field         string       `json:"field,omitempty"`
	Message       string       `json:"message"`
	MissingFields []string     `json:"missingFields,omitempty"`
	InvalidFields []FieldError `json:"invalidFields,omitempty"`
	WorkOrder     *SummaryItem `json:"workOrder,omitempty"`
}

// CancelResult 描述客户或 Agent 回滚取消工单的结构化结果。
type CancelResult struct {
	OK        bool         `json:"ok"`
	Status    string       `json:"status"` // CANCELLED, CLOSED, VALIDATION_ERROR, FORBIDDEN, NOT_FOUND
	ErrorCode string       `json:"errorCode,omitempty"`
	Message   string       `json:"message"`
	WorkOrder *SummaryItem `json:"workOrder,omitempty"`
}

// ReconcileView 供 agentgov 对账 PENDING/UNKNOWN 操作时反查工单真实落地情况。
type ReconcileView struct {
	WorkOrderID  int64
	TicketNo     string
	SceneCode    string
	Status       string
	TitleSummary string
}

// AdminWorkOrderHandleRequest 对应 POST /api/admin/tickets/:workOrderId/handle 请求体。
type AdminWorkOrderHandleRequest struct {
	Action   string `json:"action"`
	Progress string `json:"progress"`
	Result   string `json:"result"`
	Note     string `json:"note"`
}

// AdminWorkOrderPageItem 对应后台工单分页列表单行 DTO。
type AdminWorkOrderPageItem struct {
	WorkOrderID           int64      `json:"workOrderId"`
	TicketNo              string     `json:"ticketNo"`
	CustomerID            string     `json:"customerId"`
	ConversationID        string     `json:"conversationId"`
	Domain                string     `json:"domain"`
	SceneCode             string     `json:"sceneCode"`
	SceneName             string     `json:"sceneName"`
	TitleSummary          string     `json:"titleSummary"`
	ModuleName            string     `json:"moduleName"`
	Status                string     `json:"status"`
	StatusName            string     `json:"statusName"`
	Progress              string     `json:"progress"`
	AssignedStaffID       *string    `json:"assignedStaffId"`
	UnreadCustomerUpdates int        `json:"unreadCustomerUpdates"`
	CreatedAt             time.Time  `json:"createdAt"`
	UpdatedAt             time.Time  `json:"updatedAt"`
	FinishedAt            *time.Time `json:"finishedAt"`
}

// AdminWorkOrderPageResponse 对应 GET /api/admin/tickets 响应 DTO。
type AdminWorkOrderPageResponse struct {
	Items        []AdminWorkOrderPageItem `json:"items"`
	Total        int64                    `json:"total"`
	Page         int                      `json:"page"`
	PageSize     int                      `json:"pageSize"`
	StatusCounts map[string]int64         `json:"statusCounts"`
}

// AdminAttachmentItem 对应后台工单详情中的附件项（含实时签名只读预览地址）。
type AdminAttachmentItem struct {
	AttachmentID string `json:"attachmentId"`
	Name         string `json:"name"`
	Mime         string `json:"mime"`
	Size         int64  `json:"size"`
	PreviewURL   string `json:"previewUrl"`
}

// AdminEventItem 对应后台工单详情中的变更与备注流水项。
type AdminEventItem struct {
	EventID         string    `json:"eventId"`
	EventType       string    `json:"eventType"`
	ActorType       string    `json:"actorType"`
	ActorID         string    `json:"actorId"`
	SourceMessageID *string   `json:"sourceMessageId"`
	DiffJSON        string    `json:"diffJson"`
	Note            string    `json:"note"`
	CreatedAt       time.Time `json:"createdAt"`
}

// AdminWorkOrderDetailResponse 对应 GET/POST /api/admin/tickets/:workOrderId 详情响应 DTO。
type AdminWorkOrderDetailResponse struct {
	WorkOrderID           int64                 `json:"workOrderId"`
	TicketNo              string                `json:"ticketNo"`
	CustomerID            string                `json:"customerId"`
	ConversationID        string                `json:"conversationId"`
	SessionID             string                `json:"sessionId"`
	SourceMessageID       *string               `json:"sourceMessageId"`
	Domain                string                `json:"domain"`
	SceneCode             string                `json:"sceneCode"`
	SceneName             string                `json:"sceneName"`
	TitleSummary          string                `json:"titleSummary"`
	ModuleName            string                `json:"moduleName"`
	Status                string                `json:"status"`
	StatusName            string                `json:"statusName"`
	Progress              string                `json:"progress"`
	Result                string                `json:"result"`
	Payload               map[string]any        `json:"payload"`
	Attachments           []AdminAttachmentItem `json:"attachments"`
	AssignedStaffID       *string               `json:"assignedStaffId"`
	CancelReason          *string               `json:"cancelReason"`
	UnreadCustomerUpdates int                   `json:"unreadCustomerUpdates"`
	CreatedAt             time.Time             `json:"createdAt"`
	UpdatedAt             time.Time             `json:"updatedAt"`
	FinishedAt            *time.Time            `json:"finishedAt"`
	Events                []AdminEventItem      `json:"events"`
}
