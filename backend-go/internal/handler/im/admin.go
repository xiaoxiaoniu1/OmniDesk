package im

import (
	"errors"
	"io"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
)

func (h *Handler) adminConsultations(c *gin.Context, _ string) (any, error) {
	return h.consult.ListConsultations(c.Request.Context())
}

func (h *Handler) adminSessions(c *gin.Context, _ string) (any, error) {
	return h.consult.ListHumanSessions(c.Request.Context())
}

func (h *Handler) adminAISessions(c *gin.Context, _ string) (any, error) {
	return h.consult.ListAISessions(c.Request.Context())
}

func (h *Handler) adminAttachmentURL(c *gin.Context, staffID string) (any, error) {
	return h.attachment.ReadURL(c.Request.Context(), port.ActorStaff, staffID, c.Param("id"))
}

func (h *Handler) adminListConversations(c *gin.Context, staffID string) (any, error) {
	return h.chat.ListForStaff(c.Request.Context(), staffID)
}

func (h *Handler) adminListMessages(c *gin.Context, staffID string) (any, error) {
	return h.listMessages(c, port.ActorStaff, staffID, 50)
}

func (h *Handler) adminListNotes(c *gin.Context, staffID string) (any, error) {
	return h.chat.ListNotes(c.Request.Context(), staffID, c.Param("id"), c.Query("before_id"), parseIntDefault(c.Query("limit"), 50))
}

func (h *Handler) adminClaim(c *gin.Context, staffID string) (any, error) {
	return h.handoff.StaffClaim(c.Request.Context(), staffID, c.Param("id"))
}

func (h *Handler) adminTransfer(c *gin.Context, staffID string) (any, error) {
	var req struct {
		TargetStaffID string `json:"target_staff_id"`
	}
	// 空请求体沿用退回队列语义。
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		return nil, errcode.IllegalParam("请求参数格式不正确")
	}
	return h.handoff.StaffTransfer(c.Request.Context(), staffID, c.Param("id"), req.TargetStaffID)
}

func (h *Handler) adminClose(c *gin.Context, staffID string) (any, error) {
	return h.handoff.StaffClose(c.Request.Context(), staffID, c.Param("id"))
}

func (h *Handler) adminWSTicket(c *gin.Context, staffID string) (any, error) {
	return h.tickets.Issue(c.Request.Context(), port.ActorStaff, staffID, middleware.ExtractBearerToken(c))
}

func (h *Handler) adminListStaffConfigs(c *gin.Context, _ string) (any, error) {
	return h.staff.ListConfigs(c.Request.Context())
}

func (h *Handler) adminSaveStaffConfig(c *gin.Context, _ string) (any, error) {
	var req imservice.StaffConfigSaveInput
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		return nil, errcode.IllegalParam("客服配置参数格式不正确")
	}
	return h.staff.SaveConfig(c.Request.Context(), c.Param("staffId"), req)
}

func (h *Handler) adminListStaffOverview(c *gin.Context, _ string) (any, error) {
	return h.staff.Overview(c.Request.Context())
}

func (h *Handler) adminGetStaffStatus(c *gin.Context, staffID string) (any, error) {
	return h.staff.GetStatus(c.Request.Context(), staffID)
}

func (h *Handler) adminUpdateStaffStatus(c *gin.Context, staffID string) (any, error) {
	var req struct {
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Status) == "" {
		return nil, errcode.IllegalParam("状态不能为空")
	}
	return h.staff.UpdateStatus(c.Request.Context(), staffID, req.Status)
}
