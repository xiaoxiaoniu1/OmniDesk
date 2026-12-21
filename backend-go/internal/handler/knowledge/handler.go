package knowledge

import (
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	knowledgesvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/knowledge"
)

// Handler 提供后台 RAG 知识库文档管理与索引刷新的 HTTP 路由（仅 admin 角色可访问）。
type Handler struct {
	svc *knowledgesvc.Service
}

// NewHandler 构造后台 RAG 知识库 HTTP 处理器。
func NewHandler(svc *knowledgesvc.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册 /api/admin/rag/** 全部管理端路由。
func (h *Handler) RegisterRoutes(r gin.IRouter, verifier port.AuthVerifier) {
	g := r.Group("/api/admin/rag")
	if verifier != nil {
		g.Use(middleware.AdminAuth(verifier))
	}
	g.Use(requireAdmin)
	g.GET("/documents", h.listDocuments)
	g.GET("/document", h.getDocument)
	g.PUT("/document", h.saveDocument)
	g.GET("/refresh", h.refreshStatus)
	g.POST("/refresh", h.startRefresh)
	g.POST("/document/refresh", h.startDocumentRefresh)
}

func requireAdmin(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	switch {
	case admin == nil:
		c.Abort()
		response.Fail(c, errcode.Unauthorized("请先登录"))
	case admin.Access != "admin":
		c.Abort()
		response.Fail(c, errcode.Forbidden("仅管理员可管理 RAG 知识库"))
	default:
		c.Next()
	}
}

func respond(c *gin.Context, data any, err error) {
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) listDocuments(c *gin.Context) {
	limit, err := strconv.Atoi(c.DefaultQuery("limit", "100"))
	if err != nil {
		response.Fail(c, errcode.IllegalParam("分页参数无效"))
		return
	}
	res, err := h.svc.ListDocuments(c.Request.Context(), c.Query("marker"), limit, c.Query("keyword"))
	respond(c, res, err)
}

func (h *Handler) getDocument(c *gin.Context) {
	res, err := h.svc.GetDocument(c.Request.Context(), c.Query("key"))
	respond(c, res, err)
}

func (h *Handler) saveDocument(c *gin.Context) {
	var req knowledgesvc.SaveDocumentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求体格式不正确"))
		return
	}
	res, err := h.svc.SaveDocument(c.Request.Context(), req)
	respond(c, res, err)
}

func (h *Handler) refreshStatus(c *gin.Context) {
	res, err := h.svc.GetRefreshStatus(c.Request.Context())
	respond(c, res, err)
}

func (h *Handler) startRefresh(c *gin.Context) {
	res, err := h.svc.TriggerFullRefresh(c.Request.Context())
	respond(c, res, err)
}

func (h *Handler) startDocumentRefresh(c *gin.Context) {
	var req knowledgesvc.RefreshDocumentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求体格式不正确"))
		return
	}
	res, err := h.svc.TriggerDocumentRefresh(c.Request.Context(), req.Key)
	respond(c, res, err)
}
