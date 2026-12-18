package im

import (
	"errors"
	"io"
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
		client.GET("/conversation", h.clientOpenConversation)
		client.GET("/conversations/:id/messages", h.clientListMessages)
		client.GET("/conversations/:id/faq-suggestions", h.clientFAQSuggestions)
		client.GET("/conversations/:id/faq-search", h.clientFAQSearch)
		client.POST("/conversations/:id/messages/:messageId/feedback", h.clientMessageFeedback)
		client.POST("/conversations/:id/transfer", h.clientTransfer)
		client.POST("/messages/:id/faq-feedback", h.clientFAQFeedback)
		client.POST("/ws-ticket", h.clientWSTicket)
		client.POST("/conversations/:id/attachments", h.clientInitiateAttachment)
		client.POST("/attachments/:id/complete", h.clientCompleteAttachment)
		client.GET("/attachments/:id/url", h.clientAttachmentURL)
	}

	admin := r.Group("/api/admin/im", middleware.AdminAuth(h.verifier))
	{
		admin.GET("/consultations", h.adminConsultations)
		admin.GET("/sessions", h.adminSessions)
		admin.GET("/ai-sessions", h.adminAISessions)
		admin.GET("/attachments/:id/url", h.adminAttachmentURL)
		admin.GET("/conversations", h.adminListConversations)
		admin.GET("/conversations/:id/messages", h.adminListMessages)
		admin.GET("/conversations/:id/notes", h.adminListNotes)
		admin.POST("/conversations/:id/claim", h.adminClaim)
		admin.POST("/conversations/:id/transfer", h.adminTransfer)
		admin.POST("/conversations/:id/close", h.adminClose)
		admin.POST("/ws-ticket", h.adminWSTicket)
		admin.GET("/staff/configs", h.adminListStaffConfigs)
		admin.PUT("/staff/configs/:staffId", h.adminSaveStaffConfig)
		admin.GET("/staff", h.adminListStaffOverview)
		admin.GET("/staff/status", h.adminGetStaffStatus)
		admin.PUT("/staff/status", h.adminUpdateStaffStatus)
	}
}

// ==================== 客户端接口 ====================

func (h *Handler) clientOpenConversation(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	data, err := h.chat.OpenForCustomer(c.Request.Context(), cust.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) clientListMessages(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	beforeSeq, err := parseOptionalInt64(c.Query("before_seq"))
	if err != nil {
		response.Fail(c, errcode.IllegalParam("分页序号不合法"))
		return
	}
	limit := parseIntDefault(c.Query("limit"), 30)
	data, err := h.chat.ListMessages(c.Request.Context(), port.ActorCustomer, cust.UserID, c.Param("id"), beforeSeq, limit)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) clientFAQSuggestions(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	limit := parseIntDefault(c.Query("limit"), 8)
	offset := parseIntDefault(c.Query("offset"), 0)
	data, err := h.chat.FAQSuggestions(
		c.Request.Context(),
		cust.UserID,
		c.Param("id"),
		limit,
		offset,
		c.Query("product"),
		c.Query("keyword"),
	)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) clientFAQSearch(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	limit := parseIntDefault(c.Query("limit"), 6)
	data, err := h.chat.SearchFAQ(c.Request.Context(), cust.UserID, c.Param("id"), c.Query("q"), limit)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) clientMessageFeedback(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	var req struct {
		Value string `json:"value"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("评价只能选择 UP 或 DOWN"))
		return
	}
	saved, err := h.chat.FeedbackMessage(c.Request.Context(), cust.UserID, c.Param("id"), c.Param("messageId"), req.Value)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, saved)
}

func (h *Handler) clientTransfer(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	data, err := h.handoff.CustomerTransfer(c.Request.Context(), cust.UserID, c.Param("id"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) clientFAQFeedback(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	var req struct {
		Helpful *bool `json:"helpful"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Helpful == nil {
		response.Fail(c, errcode.IllegalParam("请选择是否有用"))
		return
	}
	if err := h.chat.FeedbackFAQ(c.Request.Context(), cust.UserID, c.Param("id"), *req.Helpful); err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, nil)
}

func (h *Handler) clientWSTicket(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	data, err := h.tickets.Issue(c.Request.Context(), port.ActorCustomer, cust.UserID, middleware.ExtractBearerToken(c))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) clientInitiateAttachment(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	var req struct {
		Name string `json:"name"`
		Mime string `json:"mime"`
		Size int64  `json:"size"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("附件上传参数不完整"))
		return
	}
	data, err := h.attachment.Initiate(c.Request.Context(), cust.UserID, c.Param("id"), req.Name, req.Mime, req.Size)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) clientCompleteAttachment(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	data, err := h.attachment.Complete(c.Request.Context(), cust.UserID, c.Param("id"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) clientAttachmentURL(c *gin.Context) {
	cust := middleware.CurrentCustomer(c)
	if cust == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	u, err := h.attachment.ReadURL(c.Request.Context(), port.ActorCustomer, cust.UserID, c.Param("id"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, u)
}

// ==================== 管理端接口 ====================

func (h *Handler) adminConsultations(c *gin.Context) {
	data, err := h.consult.ListConsultations(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminSessions(c *gin.Context) {
	data, err := h.consult.ListHumanSessions(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminAISessions(c *gin.Context) {
	data, err := h.consult.ListAISessions(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminAttachmentURL(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	u, err := h.attachment.ReadURL(c.Request.Context(), port.ActorStaff, admin.UserID, c.Param("id"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, u)
}

func (h *Handler) adminListConversations(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	data, err := h.chat.ListForStaff(c.Request.Context(), admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminListMessages(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	beforeSeq, err := parseOptionalInt64(c.Query("before_seq"))
	if err != nil {
		response.Fail(c, errcode.IllegalParam("分页序号不合法"))
		return
	}
	limit := parseIntDefault(c.Query("limit"), 50)
	data, err := h.chat.ListMessages(c.Request.Context(), port.ActorStaff, admin.UserID, c.Param("id"), beforeSeq, limit)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminListNotes(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	limit := parseIntDefault(c.Query("limit"), 50)
	data, err := h.chat.ListNotes(c.Request.Context(), admin.UserID, c.Param("id"), c.Query("before_id"), limit)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminClaim(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	data, err := h.handoff.StaffClaim(c.Request.Context(), admin.UserID, c.Param("id"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminTransfer(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	var req struct {
		TargetStaffID string `json:"target_staff_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	data, err := h.handoff.StaffTransfer(c.Request.Context(), admin.UserID, c.Param("id"), req.TargetStaffID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminClose(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	data, err := h.handoff.StaffClose(c.Request.Context(), admin.UserID, c.Param("id"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminWSTicket(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	data, err := h.tickets.Issue(c.Request.Context(), port.ActorStaff, admin.UserID, middleware.ExtractBearerToken(c))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminListStaffConfigs(c *gin.Context) {
	data, err := h.staff.ListConfigs(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminSaveStaffConfig(c *gin.Context) {
	var req imservice.StaffConfigSaveInput
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		response.Fail(c, errcode.IllegalParam("客服配置参数格式不正确"))
		return
	}
	data, err := h.staff.SaveConfig(c.Request.Context(), c.Param("staffId"), req)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminListStaffOverview(c *gin.Context) {
	data, err := h.staff.Overview(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminGetStaffStatus(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("未登录"))
		return
	}
	data, err := h.staff.GetStatus(c.Request.Context(), admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) adminUpdateStaffStatus(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("未登录"))
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Status) == "" {
		response.Fail(c, errcode.IllegalParam("状态不能为空"))
		return
	}
	data, err := h.staff.UpdateStatus(c.Request.Context(), admin.UserID, req.Status)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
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
