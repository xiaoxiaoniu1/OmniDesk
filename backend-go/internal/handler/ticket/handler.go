package ticket

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	ticketsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/ticket"
)

// Handler 提供后台工单统一处理台（发票工单与 Bug 工单）的 HTTP 路由。
type Handler struct {
	svc *ticketsvc.Service
}

// NewHandler 构造后台工单 HTTP 处理器。
func NewHandler(svc *ticketsvc.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册 /api/admin/tickets/** 全部管理端路由。
func (h *Handler) RegisterRoutes(r gin.IRouter, verifier port.AuthVerifier) {
	g := r.Group("/api/admin/tickets")
	if verifier != nil {
		g.Use(middleware.AdminAuth(verifier))
	}
	g.GET("", h.listOrders)
	g.GET("/:workOrderId", h.getOrderDetail)
	g.POST("/:workOrderId/handle", h.handleOrder)
}

func (h *Handler) listOrders(c *gin.Context) {
	if middleware.CurrentAdmin(c) == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	page, _ := strconv.Atoi(c.Query("page"))
	size, _ := strconv.Atoi(c.Query("pageSize"))
	orders, err := h.svc.ListAdminOrders(c.Request.Context(),
		c.Query("domain"), c.Query("sceneCode"), c.Query("status"), c.Query("keyword"), page, size)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, orders)
}

func orderTarget(c *gin.Context) (int64, string, bool) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return 0, "", false
	}
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("workOrderId")), 10, 64)
	if err != nil || id <= 0 {
		response.Fail(c, errcode.IllegalParam("工单 ID 不合法"))
		return 0, "", false
	}
	return id, admin.UserID, true
}

func (h *Handler) getOrderDetail(c *gin.Context) {
	id, staff, ok := orderTarget(c)
	if !ok {
		return
	}
	detail, err := h.svc.GetAdminOrderDetail(c.Request.Context(), id, staff)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, detail)
}

func (h *Handler) handleOrder(c *gin.Context) {
	id, staff, ok := orderTarget(c)
	if !ok {
		return
	}
	var req ticketsvc.AdminWorkOrderHandleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求体格式不正确"))
		return
	}
	detail, err := h.svc.HandleAdminOrder(c.Request.Context(), id, staff, req)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, detail)
}
