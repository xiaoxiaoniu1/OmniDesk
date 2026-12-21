package sysconfig

import (
	"errors"
	"io"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	sysconfigsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/sysconfig"
)

const localDateTimeLayout = "2006-01-02T15:04:05"

type welcomeSaveRequest struct {
	WelcomeMessage *string `json:"welcome_message"`
}

type welcomeConfigResponse struct {
	WelcomeMessage          *string `json:"welcome_message"`
	EffectiveWelcomeMessage string  `json:"effective_welcome_message"`
	DefaultWelcomeMessage   string  `json:"default_welcome_message"`
	UsingDefault            bool    `json:"using_default"`
	UpdatedBy               *string `json:"updated_by"`
	UpdatedAt               *string `json:"updated_at"`
}

type dialogSaveRequest struct {
	AgentSessionTTLHours *int `json:"agent_session_ttl_hours"`
	HumanSessionTTLHours *int `json:"human_session_ttl_hours"`
}

type dialogConfigResponse struct {
	AgentSessionTTLHours *int `json:"agent_session_ttl_hours"`
	HumanSessionTTLHours *int `json:"human_session_ttl_hours"`
	AgentEffectiveHours  int  `json:"agent_effective_hours"`
	HumanEffectiveHours  int  `json:"human_effective_hours"`
	AgentDefaultHours    int  `json:"agent_default_hours"`
	HumanDefaultHours    int  `json:"human_default_hours"`
}

// Handler 负责后台欢迎语管理与对话生命周期配置的 HTTP 入口。
type Handler struct {
	svc *sysconfigsvc.Service
}

// NewHandler 创建系统配置 HTTP 处理器。
func NewHandler(svc *sysconfigsvc.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册受 middleware.AdminAuth 保护的欢迎语与对话配置路由。
func (h *Handler) RegisterRoutes(r gin.IRouter, verifier port.AuthVerifier) {
	group := r.Group("/api/admin/config", middleware.AdminAuth(verifier))
	group.GET("/welcome", h.GetWelcome)
	group.PUT("/welcome", h.SaveWelcome)
	group.GET("/dialog", h.GetDialog)
	group.PUT("/dialog", h.SaveDialog)
}

// GetWelcome 处理 GET /api/admin/config/welcome。
func (h *Handler) GetWelcome(c *gin.Context) {
	if requireIdentity(c, true) == nil {
		return
	}
	cfg, err := h.svc.GetWelcome(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toWelcomeResponse(cfg))
}

// SaveWelcome 处理 PUT /api/admin/config/welcome。
func (h *Handler) SaveWelcome(c *gin.Context) {
	admin := requireIdentity(c, true)
	if admin == nil {
		return
	}
	var req welcomeSaveRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	cfg, err := h.svc.SaveWelcome(c.Request.Context(), req.WelcomeMessage, admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toWelcomeResponse(cfg))
}

// GetDialog 处理 GET /api/admin/config/dialog。
func (h *Handler) GetDialog(c *gin.Context) {
	if requireIdentity(c, false) == nil {
		return
	}
	cfg, err := h.svc.GetDialog(c.Request.Context())
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toDialogResponse(cfg))
}

// SaveDialog 处理 PUT /api/admin/config/dialog。
func (h *Handler) SaveDialog(c *gin.Context) {
	admin := requireIdentity(c, false)
	if admin == nil {
		return
	}
	var req dialogSaveRequest
	if !bindOptionalJSON(c, &req) {
		return
	}
	cfg, err := h.svc.SaveDialog(c.Request.Context(), req.AgentSessionTTLHours, req.HumanSessionTTLHours, admin.UserID)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toDialogResponse(cfg))
}

// 欢迎语只允许管理员维护，对话时长沿用后台登录权限。
func requireIdentity(c *gin.Context, adminOnly bool) *port.AdminIdentity {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return nil
	}
	if adminOnly && admin.Access != "admin" {
		response.Fail(c, errcode.Forbidden("仅管理员可管理欢迎语"))
		return nil
	}
	return admin
}

// 空 PUT 恢复默认值，格式错误不能被解释为重置。
func bindOptionalJSON(c *gin.Context, req any) bool {
	if err := c.ShouldBindJSON(req); err != nil && !errors.Is(err, io.EOF) {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return false
	}
	return true
}

func toWelcomeResponse(cfg *sysconfigsvc.WelcomeConfig) welcomeConfigResponse {
	return welcomeConfigResponse{
		WelcomeMessage:          cfg.WelcomeMessage,
		EffectiveWelcomeMessage: cfg.EffectiveWelcomeMessage,
		DefaultWelcomeMessage:   cfg.DefaultWelcomeMessage,
		UsingDefault:            cfg.UsingDefault,
		UpdatedBy:               cfg.UpdatedBy,
		UpdatedAt:               formatTimePtr(cfg.UpdatedAt),
	}
}

func toDialogResponse(cfg *sysconfigsvc.DialogConfig) dialogConfigResponse {
	return dialogConfigResponse{
		AgentSessionTTLHours: cfg.AgentSessionTTLHours,
		HumanSessionTTLHours: cfg.HumanSessionTTLHours,
		AgentEffectiveHours:  cfg.AgentEffectiveHours,
		HumanEffectiveHours:  cfg.HumanEffectiveHours,
		AgentDefaultHours:    cfg.AgentDefaultHours,
		HumanDefaultHours:    cfg.HumanDefaultHours,
	}
}

func formatTimePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.In(time.Local).Format(localDateTimeLayout)
	return &s
}
