package agent

import (
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/agentgov"
)

// Handler 提供后台 Agent 任务与操作 WAL 只读审计 HTTP 路由。
type Handler struct {
	svc *agentgov.Service
}

// NewHandler 构造后台 Agent 审计 HTTP 处理器。
func NewHandler(svc *agentgov.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册 /api/admin/agent/** 审计路由。
func (h *Handler) RegisterRoutes(r gin.IRouter, verifier port.AuthVerifier) {
	g := r.Group("/api/admin/agent")
	if verifier != nil {
		g.Use(middleware.AdminAuth(verifier))
	}
	g.GET("/tasks", h.listTasks)
	g.GET("/tasks/:taskId", h.taskDetail)
}

func (h *Handler) listTasks(c *gin.Context) {
	if middleware.CurrentAdmin(c) == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	pageNum, _ := strconv.Atoi(c.DefaultQuery("pageNum", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))

	res, err := h.svc.ListTasksBySession(c.Request.Context(), c.Query("sessionId"), pageNum, pageSize)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}

func (h *Handler) taskDetail(c *gin.Context) {
	if middleware.CurrentAdmin(c) == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	res, err := h.svc.GetTaskDetail(c.Request.Context(), c.Param("taskId"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, res)
}
