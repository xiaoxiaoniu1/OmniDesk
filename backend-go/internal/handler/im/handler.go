package im

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
)

// Handler 暴露客户端（/api/client/im/*）与管理端（/api/admin/im/*）全部 27 条 IM HTTP 路由。
type Handler struct {
	verifier   port.AuthVerifier
	tickets    *imservice.TicketService
	chat       *imservice.ChatService
	handoff    *imservice.HandoffService
	staff      *imservice.StaffService
	consult    *imservice.ConsultService
	attachment *imservice.AttachmentService
}

// NewHandler 创建 IM HTTP 路由处理器。
func NewHandler(
	verifier port.AuthVerifier,
	tickets *imservice.TicketService,
	chat *imservice.ChatService,
	handoff *imservice.HandoffService,
	staff *imservice.StaffService,
	consult *imservice.ConsultService,
	attachment *imservice.AttachmentService,
) *Handler {
	return &Handler{
		verifier:   verifier,
		tickets:    tickets,
		chat:       chat,
		handoff:    handoff,
		staff:      staff,
		consult:    consult,
		attachment: attachment,
	}
}

// NewHandlerFromBundle 从 im.Bundle 快捷创建 IM HTTP 路由处理器。
func NewHandlerFromBundle(verifier port.AuthVerifier, b *imservice.Bundle) *Handler {
	return NewHandler(verifier, b.Tickets, b.Chat, b.Handoff, b.Staff, b.Consult, b.Attachment)
}

// RegisterRoutes 在 Gin 路由器上挂载带鉴权中间件的客户端与管理端 IM 全部接口。
func (h *Handler) RegisterRoutes(r gin.IRouter) {
	client := r.Group("/api/client/im", middleware.CustomerAuth(h.verifier))
	{
		client.GET("/conversation", forCustomer(h.clientOpenConversation))
		client.GET("/conversations/:id/messages", forCustomer(h.clientListMessages))
		client.GET("/conversations/:id/faq-suggestions", forCustomer(h.clientFAQSuggestions))
		client.GET("/conversations/:id/faq-search", forCustomer(h.clientFAQSearch))
		client.POST("/conversations/:id/messages/:messageId/feedback", forCustomer(h.clientMessageFeedback))
		client.POST("/conversations/:id/transfer", forCustomer(h.clientTransfer))
		client.POST("/messages/:id/faq-feedback", forCustomer(h.clientFAQFeedback))
		client.POST("/ws-ticket", forCustomer(h.clientWSTicket))
		client.POST("/conversations/:id/attachments", forCustomer(h.clientInitiateAttachment))
		client.POST("/attachments/:id/complete", forCustomer(h.clientCompleteAttachment))
		client.GET("/attachments/:id/url", forCustomer(h.clientAttachmentURL))
	}

	admin := r.Group("/api/admin/im", middleware.AdminAuth(h.verifier))
	{
		admin.GET("/consultations", forStaff(h.adminConsultations))
		admin.GET("/sessions", forStaff(h.adminSessions))
		admin.GET("/ai-sessions", forStaff(h.adminAISessions))
		admin.GET("/attachments/:id/url", forStaff(h.adminAttachmentURL))
		admin.GET("/conversations", forStaff(h.adminListConversations))
		admin.GET("/conversations/:id/messages", forStaff(h.adminListMessages))
		admin.GET("/conversations/:id/notes", forStaff(h.adminListNotes))
		admin.POST("/conversations/:id/claim", forStaff(h.adminClaim))
		admin.POST("/conversations/:id/transfer", forStaff(h.adminTransfer))
		admin.POST("/conversations/:id/close", forStaff(h.adminClose))
		admin.POST("/ws-ticket", forStaff(h.adminWSTicket))
		admin.GET("/staff/configs", forStaff(h.adminListStaffConfigs))
		admin.PUT("/staff/configs/:staffId", forStaff(h.adminSaveStaffConfig))
		admin.GET("/staff", forStaff(h.adminListStaffOverview))
		admin.GET("/staff/status", forStaff(h.adminGetStaffStatus))
		admin.PUT("/staff/status", forStaff(h.adminUpdateStaffStatus))
	}
}

// 每个路由组只从相应的鉴权上下文读取身份。业务错误统一交给 response.Fail 映射。
type endpoint func(*gin.Context, string) (any, error)

func forCustomer(fn endpoint) gin.HandlerFunc {
	return func(c *gin.Context) {
		customer := middleware.CurrentCustomer(c)
		if customer == nil {
			response.Fail(c, errcode.Unauthorized("请先登录"))
			return
		}
		fn.serve(c, customer.UserID)
	}
}

func forStaff(fn endpoint) gin.HandlerFunc {
	return func(c *gin.Context) {
		admin := middleware.CurrentAdmin(c)
		if admin == nil {
			response.Fail(c, errcode.Unauthorized("请先登录"))
			return
		}
		fn.serve(c, admin.UserID)
	}
}

func (fn endpoint) serve(c *gin.Context, userID string) {
	data, err := fn(c, userID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) listMessages(c *gin.Context, actorType, actorID string, defaultLimit int) (any, error) {
	beforeSeq, err := parseOptionalInt64(c.Query("before_seq"))
	if err != nil {
		return nil, errcode.IllegalParam("分页序号不合法")
	}
	return h.chat.ListMessages(c.Request.Context(), actorType, actorID, c.Param("id"), beforeSeq, parseIntDefault(c.Query("limit"), defaultLimit))
}

func parseOptionalInt64(raw string) (*int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func parseIntDefault(raw string, def int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}
