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
	var group gin.IRouter = r
	if verifier != nil {
		group = r.Group("", middleware.AdminAuth(verifier))
	}
	group.GET("/api/admin/faq/items", h.ListItems)
	group.GET("/api/admin/faq/products", h.ListProducts)
	group.GET("/api/admin/faq/items/:faqId", h.GetItem)
	group.POST("/api/admin/faq/items", h.CreateItem)
	group.PUT("/api/admin/faq/items/:faqId", h.UpdateItem)
	group.POST("/api/admin/faq/items/:faqId/status", h.UpdateStatus)
	group.POST("/api/admin/faq/items/batch-review", h.BatchReview)
	group.POST("/api/admin/faq/import/preview", h.ImportPreview)
	group.POST("/api/admin/faq/import", h.ImportCSV)
	group.POST("/api/admin/faq/index/rebuild", h.RebuildIndex)
	group.GET("/api/admin/faq/query-logs", h.QueryLogs)
	group.GET("/api/admin/faq/feedback", h.Feedback)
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
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) ListProducts(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	data, err := h.svc.ListProducts(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) GetItem(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	data, err := h.svc.AdminGet(c.Request.Context(), c.Param("faqId"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) CreateItem(c *gin.Context) {
	admin, ok := requireAdminLogin(c)
	if !ok {
		return
	}
	var req faqsvc.AdminFAQSaveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	req.FAQID = ""
	data, err := h.svc.AdminSave(c.Request.Context(), req, admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) UpdateItem(c *gin.Context) {
	admin, ok := requireAdminLogin(c)
	if !ok {
		return
	}
	var req faqsvc.AdminFAQSaveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	req.FAQID = c.Param("faqId")
	data, err := h.svc.AdminSave(c.Request.Context(), req, admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) UpdateStatus(c *gin.Context) {
	admin, ok := requireAdminLogin(c)
	if !ok {
		return
	}
	var req faqsvc.AdminFAQStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	data, err := h.svc.AdminChangeStatus(c.Request.Context(), c.Param("faqId"), req.Status, admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) BatchReview(c *gin.Context) {
	admin, ok := requireAdminLogin(c)
	if !ok {
		return
	}
	var req faqsvc.AdminBatchReviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	count, err := h.svc.AdminBatchReview(c.Request.Context(), req.FAQIDs, req.Status, admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, count)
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
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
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
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
}

func (h *Handler) RebuildIndex(c *gin.Context) {
	if _, ok := requireAdminLogin(c); !ok {
		return
	}
	data, err := h.svc.AdminRebuildIndex(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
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
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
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
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, data)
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
	f, err := fh.Open()
	if err != nil {
		return nil, errcode.IllegalParam("CSV 读取失败")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 16<<20))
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
