package eval

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	evalsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/eval"
)

// Handler 提供后台 RAG 可观测性与评测管理的全部 HTTP 路由（仅 admin 角色可访问）。
type Handler struct {
	svc *evalsvc.Service
}

// NewHandler 构造后台 RAG 评测 HTTP 处理器。
func NewHandler(svc *evalsvc.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册 /api/admin/eval/** 全部路由（注意静态路径如 /runs/compare 必须在 /:runId 之前注册或由 Gin 前缀树精确匹配）。
func (h *Handler) RegisterRoutes(r gin.IRouter, verifier port.AuthVerifier) {
	g := r.Group("/api/admin/eval")
	if verifier != nil {
		g.Use(middleware.AdminAuth(verifier))
	}

	g.Use(requireAdmin)
	g.GET("/health", h.health)
	g.GET("/overview", h.overview)

	g.GET("/datasets", h.listDatasets)
	g.POST("/datasets", h.createDataset)
	g.POST("/datasets/bootstrap-default", h.bootstrapDefault)
	g.DELETE("/datasets/:datasetId", h.deleteDataset)
	g.GET("/datasets/:datasetId/cases", h.listCases)
	g.POST("/datasets/:datasetId/cases", h.createCase)
	g.POST("/datasets/:datasetId/import", h.importCases)

	g.PUT("/cases/:caseId", h.updateCase)
	g.DELETE("/cases/:caseId", h.deleteCase)

	g.GET("/runs", h.listRuns)
	g.POST("/runs", h.startRun)
	g.POST("/runs/online-sample", h.startOnlineSample)
	g.GET("/runs/compare", h.compareRuns)
	g.GET("/runs/:runId", h.getRun)
	g.POST("/runs/:runId/cancel", h.cancelRun)
	g.GET("/runs/:runId/results", h.listResults)

	g.GET("/results/:resultId", h.getResult)
	g.POST("/results/:resultId/review", h.reviewResult)

	g.GET("/traces", h.listTraces)
	g.POST("/traces/:traceId/promote", h.promoteTrace)
}

func requireAdmin(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		c.Abort()
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return
	}
	if admin.Access != "admin" {
		c.Abort()
		response.Fail(c, errcode.Forbidden("仅管理员可使用 RAG 评测"))
	}
}

func bind(c *gin.Context, dst any) bool {
	if err := c.ShouldBindJSON(dst); err != nil {
		response.Fail(c, errcode.IllegalParam("请求体格式不正确"))
		return false
	}
	return true
}

func respond(c *gin.Context, data any, err error) {
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func pagination(c *gin.Context) (int, int) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("size", "20"))
	return page, size
}

func parseOptionalBool(raw string) *bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	b, err := strconv.ParseBool(trimmed)
	if err != nil {
		return nil
	}
	return &b
}

func (h *Handler) health(c *gin.Context) {
	res, err := h.svc.Health(c.Request.Context())
	respond(c, res, err)
}

func (h *Handler) overview(c *gin.Context) {
	trendLimit, _ := strconv.Atoi(c.DefaultQuery("trendLimit", "12"))
	res, err := h.svc.Overview(c.Request.Context(), trendLimit)
	respond(c, res, err)
}

func (h *Handler) listDatasets(c *gin.Context) {
	res, err := h.svc.ListDatasets(c.Request.Context())
	respond(c, res, err)
}

func (h *Handler) createDataset(c *gin.Context) {
	var req evalsvc.DatasetCreateRequest
	if !bind(c, &req) {
		return
	}
	res, err := h.svc.CreateDataset(c.Request.Context(), req.Name, req.Description, middleware.CurrentAdmin(c).UserID)
	respond(c, res, err)
}

func (h *Handler) deleteDataset(c *gin.Context) {
	respond(c, nil, h.svc.DeleteDataset(c.Request.Context(), c.Param("datasetId")))
}

func (h *Handler) bootstrapDefault(c *gin.Context) {
	res, err := h.svc.BootstrapDefaultDataset(c.Request.Context(), middleware.CurrentAdmin(c).UserID)
	respond(c, res, err)
}

func (h *Handler) listCases(c *gin.Context) {
	page, size := pagination(c)
	res, err := h.svc.ListCases(
		c.Request.Context(),
		c.Param("datasetId"),
		c.Query("keyword"),
		c.Query("expectedChannel"),
		c.Query("expectedBehavior"),
		parseOptionalBool(c.Query("enabled")),
		page,
		size,
	)
	respond(c, res, err)
}

func (h *Handler) createCase(c *gin.Context) {
	var req evalsvc.CaseSaveRequest
	if !bind(c, &req) {
		return
	}
	res, err := h.svc.CreateCase(c.Request.Context(), c.Param("datasetId"), req)
	respond(c, res, err)
}

func (h *Handler) updateCase(c *gin.Context) {
	var req evalsvc.CaseSaveRequest
	if !bind(c, &req) {
		return
	}
	res, err := h.svc.UpdateCase(c.Request.Context(), c.Param("caseId"), req)
	respond(c, res, err)
}

func (h *Handler) deleteCase(c *gin.Context) {
	respond(c, nil, h.svc.DeleteCase(c.Request.Context(), c.Param("caseId")))
}

func (h *Handler) importCases(c *gin.Context) {
	var req evalsvc.ImportJSONLRequest
	if !bind(c, &req) {
		return
	}
	res, err := h.svc.ImportJSONL(c.Request.Context(), c.Param("datasetId"), req.CasesJSONL, req.ReferencesJSONL)
	respond(c, res, err)
}

func (h *Handler) listRuns(c *gin.Context) {
	page, size := pagination(c)
	res, err := h.svc.ListRuns(
		c.Request.Context(),
		c.Query("runType"),
		c.Query("status"),
		c.Query("datasetId"),
		page,
		size,
	)
	respond(c, res, err)
}

func (h *Handler) startRun(c *gin.Context) {
	var req evalsvc.StartRunRequest
	if !bind(c, &req) {
		return
	}
	res, err := h.svc.StartOfflineRun(c.Request.Context(), req, middleware.CurrentAdmin(c).UserID)
	respond(c, res, err)
}

func (h *Handler) startOnlineSample(c *gin.Context) {
	var req evalsvc.OnlineSampleRequest
	if !bind(c, &req) {
		return
	}
	res, err := h.svc.StartOnlineSampleRun(c.Request.Context(), req, middleware.CurrentAdmin(c).UserID)
	respond(c, res, err)
}

func (h *Handler) compareRuns(c *gin.Context) {
	res, err := h.svc.CompareRuns(c.Request.Context(), c.Query("beforeRunId"), c.Query("afterRunId"))
	respond(c, res, err)
}

func (h *Handler) getRun(c *gin.Context) {
	res, err := h.svc.GetRun(c.Request.Context(), c.Param("runId"))
	respond(c, res, err)
}

func (h *Handler) cancelRun(c *gin.Context) {
	res, err := h.svc.CancelRun(c.Request.Context(), c.Param("runId"))
	respond(c, res, err)
}

func (h *Handler) listResults(c *gin.Context) {
	page, size := pagination(c)
	res, err := h.svc.ListResults(
		c.Request.Context(),
		c.Param("runId"),
		c.Query("actualChannel"),
		c.Query("reviewStatus"),
		c.Query("expectedBehavior"),
		parseOptionalBool(c.Query("lowScoreOnly")),
		c.Query("keyword"),
		page,
		size,
	)
	respond(c, res, err)
}

func (h *Handler) getResult(c *gin.Context) {
	res, err := h.svc.GetResult(c.Request.Context(), c.Param("resultId"))
	respond(c, res, err)
}

func (h *Handler) reviewResult(c *gin.Context) {
	var req evalsvc.ReviewRequest
	if !bind(c, &req) {
		return
	}
	res, err := h.svc.ReviewResult(c.Request.Context(), c.Param("resultId"), req.ReviewStatus, req.ReviewNote)
	respond(c, res, err)
}

func (h *Handler) listTraces(c *gin.Context) {
	page, size := pagination(c)
	res, err := h.svc.ListTraces(
		c.Request.Context(),
		c.Query("channel"),
		c.Query("feedback"),
		c.Query("answerStatus"),
		parseOptionalBool(c.Query("faqBridged")),
		c.Query("keyword"),
		c.Query("startTime"),
		c.Query("endTime"),
		page,
		size,
	)
	respond(c, res, err)
}

func (h *Handler) promoteTrace(c *gin.Context) {
	var req evalsvc.PromoteTraceRequest
	if !bind(c, &req) {
		return
	}
	res, err := h.svc.PromoteTrace(c.Request.Context(), c.Param("traceId"), req)
	respond(c, res, err)
}
