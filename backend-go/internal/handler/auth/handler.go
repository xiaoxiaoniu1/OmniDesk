package auth

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	authsvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/auth"
)

const (
	adminCookiePath          = "/api/login"
	adminLegacyCookiePath    = "/api"
	customerCookiePath       = "/api/client/login"
	customerLegacyCookiePath = "/api/client"
)

type emailCodeRequest struct {
	Email string `json:"email"`
}

type adminLoginRequest struct {
	Email   string `json:"email"`
	Captcha string `json:"captcha"`
	Type    string `json:"type"`
}

type adminLoginResponse struct {
	Type             string `json:"type"`
	CurrentAuthority string `json:"currentAuthority"`
	AccessToken      string `json:"accessToken"`
}

type adminAccessTokenResponse struct {
	AccessToken string `json:"accessToken"`
}

type currentUserResponse struct {
	UserID string `json:"userid"`
	Name   string `json:"name"`
	Avatar string `json:"avatar"`
	Email  string `json:"email"`
	Access string `json:"access"`
}

type customerLoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type customerLoginResponse struct {
	UserID      string `json:"user_id"`
	Username    string `json:"username"`
	Nickname    string `json:"nickname"`
	AccessToken string `json:"access_token"`
	ExpiresAt   int64  `json:"expires_at"`
}

type customerAccessTokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresAt   int64  `json:"expires_at"`
}

// Handler 负责管理端与客户端登录、刷新、登出及当前用户查询 HTTP 入口。
type Handler struct {
	svc *authsvc.Service
}

// NewHandler 创建认证 HTTP 处理器。
func NewHandler(svc *authsvc.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册管理端与客户端全部认证路由。
func (h *Handler) RegisterRoutes(r gin.IRouter) {
	r.POST("/api/login/captcha", h.SendCaptcha)
	r.POST("/api/login/account", h.AdminLogin)
	r.POST("/api/login/refresh", h.AdminRefresh)
	r.POST("/api/login/outLogin", h.AdminLogout)
	r.GET("/api/currentUser", middleware.AdminAuth(h.svc), h.CurrentUser)

	r.POST("/api/client/login/account", h.CustomerLogin)
	r.POST("/api/client/login/refresh", h.CustomerRefresh)
	r.POST("/api/client/login/outLogin", h.CustomerLogout)
}

// SendCaptcha 处理 POST /api/login/captcha。
func (h *Handler) SendCaptcha(c *gin.Context) {
	var req emailCodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	if err := h.svc.SendAdminCode(c.Request.Context(), req.Email); err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, nil)
}

// AdminLogin 处理 POST /api/login/account。
func (h *Handler) AdminLogin(c *gin.Context) {
	var req adminLoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	res, err := h.svc.AdminLogin(c.Request.Context(), req.Email, req.Captcha, req.Type)
	if err != nil {
		response.Fail(c, err)
		return
	}
	h.writeAdminCookie(c, res.SessionToken, int(res.SessionTTL.Seconds()))
	response.OK(c, adminLoginResponse{
		Type:             res.Type,
		CurrentAuthority: res.Access,
		AccessToken:      res.AccessToken,
	})
}

// AdminRefresh 处理 POST /api/login/refresh。
func (h *Handler) AdminRefresh(c *gin.Context) {
	sessionToken := h.readCookie(c, h.svc.Config().Admin.SessionCookieName)
	accessToken := h.svc.RefreshAdminAccessToken(c.Request.Context(), sessionToken)
	if accessToken == "" {
		response.Fail(c, errcode.Unauthorized("未登录或登录已过期"))
		return
	}
	response.OK(c, adminAccessTokenResponse{
		AccessToken: accessToken,
	})
}

// AdminLogout 处理 POST /api/login/outLogin。
func (h *Handler) AdminLogout(c *gin.Context) {
	sessionToken := h.readCookie(c, h.svc.Config().Admin.SessionCookieName)
	bearer := middleware.ExtractBearerToken(c)
	h.svc.AdminLogout(c.Request.Context(), sessionToken, bearer)
	h.clearAdminCookie(c)
	response.OK(c, nil)
}

// CurrentUser 处理 GET /api/currentUser。
func (h *Handler) CurrentUser(c *gin.Context) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("未登录或登录已过期"))
		return
	}
	response.OK(c, currentUserResponse{
		UserID: admin.UserID,
		Name:   admin.Nickname,
		Avatar: admin.Avatar,
		Email:  admin.Email,
		Access: admin.Access,
	})
}

// CustomerLogin 处理 POST /api/client/login/account。
func (h *Handler) CustomerLogin(c *gin.Context) {
	var req customerLoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	res, err := h.svc.CustomerLogin(c.Request.Context(), req.Username, req.Password)
	if err != nil {
		response.Fail(c, err)
		return
	}
	h.writeCustomerCookie(c, res.SessionToken, int(res.SessionTTL.Seconds()))
	response.OK(c, customerLoginResponse{
		UserID:      res.UserID,
		Username:    res.Username,
		Nickname:    res.Nickname,
		AccessToken: res.AccessToken,
		ExpiresAt:   res.ExpiresAt,
	})
}

// CustomerRefresh 处理 POST /api/client/login/refresh。
func (h *Handler) CustomerRefresh(c *gin.Context) {
	sessionToken := h.readCookie(c, h.svc.Config().Customer.SessionCookieName)
	res := h.svc.RefreshCustomerAccessToken(c.Request.Context(), sessionToken)
	if res == nil {
		response.Fail(c, errcode.Unauthorized("未登录或登录已过期"))
		return
	}
	response.OK(c, customerAccessTokenResponse{
		AccessToken: res.AccessToken,
		ExpiresAt:   res.ExpiresAt,
	})
}

// CustomerLogout 处理 POST /api/client/login/outLogin。
func (h *Handler) CustomerLogout(c *gin.Context) {
	sessionToken := h.readCookie(c, h.svc.Config().Customer.SessionCookieName)
	bearer := middleware.ExtractBearerToken(c)
	h.svc.CustomerLogout(c.Request.Context(), sessionToken, bearer)
	h.clearCustomerCookie(c)
	response.OK(c, nil)
}

func (h *Handler) writeAdminCookie(c *gin.Context, token string, ttlSeconds int) {
	cfg := h.svc.Config().Admin
	clearCookieAtPath(c.Writer, cfg.SessionCookieName, adminLegacyCookiePath, cfg.SessionCookieSecure)
	setCookieAtPath(c.Writer, cfg.SessionCookieName, token, adminCookiePath, ttlSeconds, cfg.SessionCookieSecure)
}

func (h *Handler) clearAdminCookie(c *gin.Context) {
	cfg := h.svc.Config().Admin
	clearCookieAtPath(c.Writer, cfg.SessionCookieName, adminCookiePath, cfg.SessionCookieSecure)
	clearCookieAtPath(c.Writer, cfg.SessionCookieName, adminLegacyCookiePath, cfg.SessionCookieSecure)
}

func (h *Handler) writeCustomerCookie(c *gin.Context, token string, ttlSeconds int) {
	cfg := h.svc.Config().Customer
	clearCookieAtPath(c.Writer, cfg.SessionCookieName, customerLegacyCookiePath, cfg.SessionCookieSecure)
	setCookieAtPath(c.Writer, cfg.SessionCookieName, token, customerCookiePath, ttlSeconds, cfg.SessionCookieSecure)
}

func (h *Handler) clearCustomerCookie(c *gin.Context) {
	cfg := h.svc.Config().Customer
	clearCookieAtPath(c.Writer, cfg.SessionCookieName, customerCookiePath, cfg.SessionCookieSecure)
	clearCookieAtPath(c.Writer, cfg.SessionCookieName, customerLegacyCookiePath, cfg.SessionCookieSecure)
}

func setCookieAtPath(w http.ResponseWriter, name, value, path string, maxAgeSeconds int, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		MaxAge:   maxAgeSeconds,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearCookieAtPath(w http.ResponseWriter, name, path string, secure bool) {
	// net/http 中 MaxAge < 0 才会输出 Max-Age=0
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (h *Handler) readCookie(c *gin.Context, name string) string {
	for _, ck := range c.Request.Cookies() {
		if ck.Name == name && ck.Value != "" {
			return ck.Value
		}
	}
	val, err := c.Cookie(name)
	if err != nil {
		return ""
	}
	return val
}
