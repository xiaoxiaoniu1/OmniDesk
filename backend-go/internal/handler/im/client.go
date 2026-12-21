package im

import (
	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
)

func (h *Handler) clientOpenConversation(c *gin.Context, customerID string) (any, error) {
	return h.chat.OpenForCustomer(c.Request.Context(), customerID)
}

func (h *Handler) clientListMessages(c *gin.Context, customerID string) (any, error) {
	return h.listMessages(c, port.ActorCustomer, customerID, 30)
}

func (h *Handler) clientFAQSuggestions(c *gin.Context, customerID string) (any, error) {
	return h.chat.FAQSuggestions(c.Request.Context(), customerID, c.Param("id"),
		parseIntDefault(c.Query("limit"), 8), parseIntDefault(c.Query("offset"), 0), c.Query("product"), c.Query("keyword"))
}

func (h *Handler) clientFAQSearch(c *gin.Context, customerID string) (any, error) {
	return h.chat.SearchFAQ(c.Request.Context(), customerID, c.Param("id"), c.Query("q"), parseIntDefault(c.Query("limit"), 6))
}

func (h *Handler) clientMessageFeedback(c *gin.Context, customerID string) (any, error) {
	var req struct {
		Value string `json:"value"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		return nil, errcode.IllegalParam("评价只能选择 UP 或 DOWN")
	}
	return h.chat.FeedbackMessage(c.Request.Context(), customerID, c.Param("id"), c.Param("messageId"), req.Value)
}

func (h *Handler) clientTransfer(c *gin.Context, customerID string) (any, error) {
	return h.handoff.CustomerTransfer(c.Request.Context(), customerID, c.Param("id"))
}

func (h *Handler) clientFAQFeedback(c *gin.Context, customerID string) (any, error) {
	var req struct {
		Helpful *bool `json:"helpful"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Helpful == nil {
		return nil, errcode.IllegalParam("请选择是否有用")
	}
	return nil, h.chat.FeedbackFAQ(c.Request.Context(), customerID, c.Param("id"), *req.Helpful)
}

func (h *Handler) clientWSTicket(c *gin.Context, customerID string) (any, error) {
	return h.tickets.Issue(c.Request.Context(), port.ActorCustomer, customerID, middleware.ExtractBearerToken(c))
}

func (h *Handler) clientInitiateAttachment(c *gin.Context, customerID string) (any, error) {
	var req struct {
		Name string `json:"name"`
		Mime string `json:"mime"`
		Size int64  `json:"size"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		return nil, errcode.IllegalParam("附件上传参数不完整")
	}
	return h.attachment.Initiate(c.Request.Context(), customerID, c.Param("id"), req.Name, req.Mime, req.Size)
}

func (h *Handler) clientCompleteAttachment(c *gin.Context, customerID string) (any, error) {
	return h.attachment.Complete(c.Request.Context(), customerID, c.Param("id"))
}

func (h *Handler) clientAttachmentURL(c *gin.Context, customerID string) (any, error) {
	return h.attachment.ReadURL(c.Request.Context(), port.ActorCustomer, customerID, c.Param("id"))
}
