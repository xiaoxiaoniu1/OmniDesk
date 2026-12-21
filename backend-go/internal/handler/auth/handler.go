package auth

import (
	"net/http"
	"time"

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
	svc             *authsvc.Service
	admin, customer sessionCookie
}

// NewHandler 创建认证 HTTP 处理器。
func NewHandler(svc *authsvc.Service) *Handler {
	cfg := svc.Config()
	return &Handler{
		svc: svc,
		admin: sessionCookie{
			name: cfg.Admin.SessionCookieName, secure: cfg.Admin.SessionCookieSecure,
			path: adminCookiePath, legacyPath: adminLegacyCookiePath,
		},
		customer: sessionCookie{
			name: cfg.Customer.SessionCookieName, secure: cfg.Customer.SessionCookieSecure,
			path: customerCookiePath, legacyPath: customerLegacyCookiePath,
		},
	}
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
	if !bindJSON(c, &req) {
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
	if !bindJSON(c, &req) {
		return
	}
	res, err := h.svc.AdminLogin(c.Request.Context(), req.Email, req.Captcha, req.Type)
	if err != nil {
		response.Fail(c, err)
		return
	}
	h.admin.write(c, res.SessionToken, res.SessionTTL)
	response.OK(c, adminLoginResponse{
		Type:             res.Type,
		CurrentAuthority: res.Access,
		AccessToken:      res.AccessToken,
	})
}

// AdminRefresh 处理 POST /api/login/refresh。
func (h *Handler) AdminRefresh(c *gin.Context) {
	sessionToken := h.admin.read(c)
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
	sessionToken := h.admin.read(c)
	bearer := middleware.ExtractBearerToken(c)
	h.svc.AdminLogout(c.Request.Context(), sessionToken, bearer)
	h.admin.clear(c)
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
	if !bindJSON(c, &req) {
		return
	}
	res, err := h.svc.CustomerLogin(c.Request.Context(), req.Username, req.Password)
	if err != nil {
		response.Fail(c, err)
		return
	}
	h.customer.write(c, res.SessionToken, res.SessionTTL)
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
	sessionToken := h.customer.read(c)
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
	sessionToken := h.customer.read(c)
	bearer := middleware.ExtractBearerToken(c)
	h.svc.CustomerLogout(c.Request.Context(), sessionToken, bearer)
	h.customer.clear(c)
	response.OK(c, nil)
}

func bindJSON(c *gin.Context, req any) bool {
	if err := c.ShouldBindJSON(req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return false
	}
	return true
}

type sessionCookie struct {
	name, path, legacyPath string
	secure                 bool
}

func (ck sessionCookie) read(c *gin.Context) string {
	// 旧路径的同名空 Cookie 不能遮住当前会话。
	for _, cookie := range c.Request.CookiesNamed(ck.name) {
		if cookie.Value != "" {
			return cookie.Value
		}
	}
	return ""
}

func (ck sessionCookie) write(c *gin.Context, token string, ttl time.Duration) {
	ck.set(c, ck.legacyPath, "", -1)
	ck.set(c, ck.path, token, int(ttl/time.Second))
}

func (ck sessionCookie) clear(c *gin.Context) {
	ck.set(c, ck.path, "", -1)
	ck.set(c, ck.legacyPath, "", -1)
}

func (ck sessionCookie) set(c *gin.Context, path, token string, age int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: ck.name, Value: token, Path: path, MaxAge: age,
		HttpOnly: true, Secure: ck.secure, SameSite: http.SameSiteLaxMode,
	})
}
