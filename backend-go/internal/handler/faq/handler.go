package faq

import (
	"io"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	faqsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/faq"
)

// Handler 提供 FAQ 管理后台全部 12 条 HTTP 接口路由。
type Handler struct {
	svc *faqsvc.Service
}

// NewHandler 创建 FAQ 管理后台 HTTP 处理器。
func NewHandler(svc *faqsvc.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册 /api/admin/faq/** 全部路由；传入 verifier 非空时挂载 middleware.AdminAuth。
func (h *Handler) RegisterRoutes(r gin.IRouter, verifier port.AuthVerifier) {
	group := r.Group("/api/admin/faq")
	if verifier != nil {
		group.Use(middleware.AdminAuth(verifier))
	}
	group.GET("/items", h.ListItems)
	group.GET("/products", h.ListProducts)
	group.GET("/items/:faqId", h.GetItem)
	group.POST("/items", h.CreateItem)
	group.PUT("/items/:faqId", h.UpdateItem)
	group.POST("/items/:faqId/status", h.UpdateStatus)
	group.POST("/items/batch-review", h.BatchReview)
	group.POST("/import/preview", h.ImportPreview)
	group.POST("/import", h.ImportCSV)
	group.POST("/index/rebuild", h.RebuildIndex)
	group.GET("/query-logs", h.QueryLogs)
	group.GET("/feedback", h.Feedback)
}

func (h *Handler) ListItems(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	q := faqsvc.AdminFAQQuery{
		Product:            c.Query("product"),
		Status:             c.Query("status"),
		NeedReview:         parseOptionalBool(c.Query("needReview")),
		QualityFlag:        c.Query("qualityFlag"),
		Keyword:            c.Query("keyword"),
		SourceUpdatedStart: c.Query("sourceUpdatedStart"),
		SourceUpdatedEnd:   c.Query("sourceUpdatedEnd"),
		Page:               parseIntDefault(c.Query("page"), 1),
		Size:               parseIntDefault(c.Query("size"), 20),
	}
	data, err := h.svc.AdminPage(c.Request.Context(), q)
	respond(c, data, err)
}

func (h *Handler) ListProducts(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	data, err := h.svc.ListProducts(c.Request.Context())
	respond(c, data, err)
}

func (h *Handler) GetItem(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	data, err := h.svc.AdminGet(c.Request.Context(), c.Param("faqId"))
	respond(c, data, err)
}

func (h *Handler) CreateItem(c *gin.Context) {
	h.saveItem(c, "")
}

func (h *Handler) UpdateItem(c *gin.Context) {
	h.saveItem(c, c.Param("faqId"))
}

func (h *Handler) saveItem(c *gin.Context, id string) {
	admin, ok := requireAdminLogin(c)
	if !ok {
		return
	}
	var req faqsvc.AdminFAQSaveRequest
	if !bindJSON(c, &req) {
		return
	}
	req.FAQID = id
	data, err := h.svc.AdminSave(c.Request.Context(), req, admin.UserID)
	respond(c, data, err)
}

func (h *Handler) UpdateStatus(c *gin.Context) {
	admin, ok := requireAdminLogin(c)
	if !ok {
		return
	}
	var req faqsvc.AdminFAQStatusRequest
	if !bindJSON(c, &req) {
		return
	}
	data, err := h.svc.AdminChangeStatus(c.Request.Context(), c.Param("faqId"), req.Status, admin.UserID)
	respond(c, data, err)
}

func (h *Handler) BatchReview(c *gin.Context) {
	admin, ok := requireAdminLogin(c)
	if !ok {
		return
	}
	var req faqsvc.AdminBatchReviewRequest
	if !bindJSON(c, &req) {
		return
	}
	count, err := h.svc.AdminBatchReview(c.Request.Context(), req.FAQIDs, req.Status, admin.UserID)
	respond(c, count, err)
}

func (h *Handler) ImportPreview(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	raw, err := readMultipartFile(c, "file")
	if err != nil {
		response.Fail(c, err)
		return
	}
	data, err := h.svc.AdminImportPreview(c.Request.Context(), raw)
	respond(c, data, err)
}

func (h *Handler) ImportCSV(c *gin.Context) {
	admin, ok := requireAdminLogin(c)
	if !ok {
		return
	}
	raw, err := readMultipartFile(c, "file")
	if err != nil {
		response.Fail(c, err)
		return
	}
	data, err := h.svc.AdminImportCSV(c.Request.Context(), raw, admin.UserID)
	respond(c, data, err)
}

func (h *Handler) RebuildIndex(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	data, err := h.svc.AdminRebuildIndex(c.Request.Context())
	respond(c, data, err)
}

func (h *Handler) QueryLogs(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	q := faqsvc.AdminQueryLogFilter{
		CustomerID:  c.Query("customerId"),
		MatchType:   c.Query("matchType"),
		RawQuestion: c.Query("rawQuestion"),
		FAQKeyword:  c.Query("faqKeyword"),
		StartTime:   c.Query("startTime"),
		EndTime:     c.Query("endTime"),
		Page:        parseIntDefault(c.Query("page"), 1),
		Size:        parseIntDefault(c.Query("size"), 20),
	}
	data, err := h.svc.AdminQueryLogs(c.Request.Context(), q)
	respond(c, data, err)
}

func (h *Handler) Feedback(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	q := faqsvc.AdminFeedbackFilter{
		Product:    c.Query("product"),
		Helpful:    parseOptionalBool(c.Query("helpful")),
		CustomerID: c.Query("customerId"),
		FAQKeyword: c.Query("faqKeyword"),
		StartTime:  c.Query("startTime"),
		EndTime:    c.Query("endTime"),
		Page:       parseIntDefault(c.Query("page"), 1),
		Size:       parseIntDefault(c.Query("size"), 20),
	}
	data, err := h.svc.AdminFeedbackPage(c.Request.Context(), q)
	respond(c, data, err)
}

func respond(c *gin.Context, data any, err error) {
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func bindJSON(c *gin.Context, req any) bool {
	if err := c.ShouldBindJSON(req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return false
	}
	return true
}

func requireAdminLogin(c *gin.Context) (*port.AdminIdentity, bool) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return nil, false
	}
	return admin, true
}

func readMultipartFile(c *gin.Context, field string) ([]byte, error) {
	fh, err := c.FormFile(field)
	if err != nil || fh == nil {
		return nil, errcode.IllegalParam("请上传 CSV 文件")
	}
	const maxCSVBytes = 16 << 20
	if fh.Size > maxCSVBytes {
		return nil, errcode.IllegalParam("CSV 文件不能超过 16 MiB")
	}
	f, err := fh.Open()
	if err != nil {
		return nil, errcode.IllegalParam("CSV 读取失败")
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil || len(raw) == 0 {
		return nil, errcode.IllegalParam("请上传 CSV 文件")
	}
	return raw, nil
}

func parseOptionalBool(raw string) *bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if b, err := strconv.ParseBool(raw); err == nil {
		return &b
	}
	return nil
}

func parseIntDefault(raw string, fallback int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
		return v
	}
	return fallback
}
