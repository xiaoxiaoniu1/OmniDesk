package prompt

import (
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	promptsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/prompt"
)

const localDateTimeLayout = "2006-01-02T15:04:05"

type savePromptRequest struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
}

type promptVersionResponse struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Label     string `json:"label"`
	Name      string `json:"name"`
	Content   string `json:"content"`
	Enabled   bool   `json:"enabled"`
	Revision  string `json:"revision"`
	CreatedBy string `json:"createdBy"`
	CreatedAt string `json:"createdAt"`
}

type promptDefaultResponse struct {
	Type           string  `json:"type"`
	Label          string  `json:"label"`
	DefaultContent string  `json:"defaultContent"`
	CurrentContent string  `json:"currentContent"`
	MatchesDefault bool    `json:"matchesDefault"`
	Revision       string  `json:"revision"`
	UpdatedBy      *string `json:"updatedBy"`
	UpdatedAt      *string `json:"updatedAt"`
}

// Handler 负责后台系统提示词多版本管理的 HTTP 入口。
type Handler struct {
	svc *promptsvc.Service
}

// NewHandler 创建系统提示词 HTTP 处理器。
func NewHandler(svc *promptsvc.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册受 middleware.AdminAuth 保护的提示词管理路由。
func (h *Handler) RegisterRoutes(r gin.IRouter, verifier port.AuthVerifier) {
	group := r.Group("/api/admin/system/prompts", middleware.AdminAuth(verifier))
	group.GET("", h.List)
	group.GET("/defaults", h.Defaults)
	group.POST("", h.Create)
	group.POST("/:id/activate", h.Activate)
	group.POST("/:id/disable", h.Disable)
	// Gin 路由树要求同一层级通配参数同名；URL 契约仍为 /api/admin/system/prompts/{type}/reset-default
	group.POST("/:id/reset-default", h.ResetToDefault)
	group.DELETE("/:id", h.Delete)
}

// List 处理 GET /api/admin/system/prompts。
func (h *Handler) List(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	items, err := h.svc.List(c.Request.Context(), c.Query("type"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	out := make([]promptVersionResponse, 0, len(items))
	for _, item := range items {
		out = append(out, toVersionResponse(item))
	}
	response.OK(c, out)
}

// Defaults 处理 GET /api/admin/system/prompts/defaults。
func (h *Handler) Defaults(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	items, err := h.svc.Defaults(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	out := make([]promptDefaultResponse, 0, len(items))
	for _, item := range items {
		out = append(out, toDefaultResponse(item))
	}
	response.OK(c, out)
}

// Create 处理 POST /api/admin/system/prompts。
func (h *Handler) Create(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	var req savePromptRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	item, err := h.svc.Create(c.Request.Context(), req.Type, req.Name, req.Content, admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toVersionResponse(*item))
}

// Activate 处理 POST /api/admin/system/prompts/:id/activate。
func (h *Handler) Activate(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	item, err := h.svc.Activate(c.Request.Context(), c.Param("id"), admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toVersionResponse(*item))
}

// Disable 处理 POST /api/admin/system/prompts/:id/disable。
func (h *Handler) Disable(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	item, err := h.svc.Disable(c.Request.Context(), c.Param("id"), admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toVersionResponse(*item))
}

// ResetToDefault 处理 POST /api/admin/system/prompts/:type/reset-default。
func (h *Handler) ResetToDefault(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	promptType := c.Param("id")
	if promptType == "" {
		promptType = c.Param("type")
	}
	item, err := h.svc.ResetToDefault(c.Request.Context(), promptType, admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toVersionResponse(*item))
}

// Delete 处理 DELETE /api/admin/system/prompts/:id。
func (h *Handler) Delete(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	if err := h.svc.Delete(c.Request.Context(), c.Param("id"), admin.UserID); err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, nil)
}

func requireAdmin(c *gin.Context) (*port.AdminIdentity, bool) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return nil, false
	}
	if admin.Access != "admin" {
		response.Fail(c, errcode.Forbidden("仅管理员可管理提示词"))
		return nil, false
	}
	return admin, true
}

func toVersionResponse(item promptsvc.PromptVersionItem) promptVersionResponse {
	return promptVersionResponse{
		ID:        item.ID,
		Type:      item.Type,
		Label:     item.Label,
		Name:      item.Name,
		Content:   item.Content,
		Enabled:   item.Enabled,
		Revision:  item.Revision,
		CreatedBy: item.CreatedBy,
		CreatedAt: formatTime(item.CreatedAt),
	}
}

func toDefaultResponse(item promptsvc.PromptDefaultItem) promptDefaultResponse {
	return promptDefaultResponse{
		Type:           item.Type,
		Label:          item.Label,
		DefaultContent: item.DefaultContent,
		CurrentContent: item.CurrentContent,
		MatchesDefault: item.MatchesDefault,
		Revision:       item.Revision,
		UpdatedBy:      item.UpdatedBy,
		UpdatedAt:      formatTimePtr(item.UpdatedAt),
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(time.Local).Format(localDateTimeLayout)
}

func formatTimePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.In(time.Local).Format(localDateTimeLayout)
	return &s
}
