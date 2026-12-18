package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
)

const (
	ctxKeyAdmin    = "omnidesk.admin"
	ctxKeyCustomer = "omnidesk.customer"
	ctxKeyTraceID  = "omnidesk.trace_id"
)

// TraceAndRecovery 注入请求级 X-Trace-Id 并拦截 Panic 返回统一 JSON。
func TraceAndRecovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		traceID := strings.TrimSpace(c.GetHeader("X-Trace-Id"))
		if traceID == "" {
			traceID = ids.NewID()
		}
		c.Set(ctxKeyTraceID, traceID)
		c.Header("X-Trace-Id", traceID)

		defer func() {
			if rec := recover(); rec != nil {
				logger.L().Error("http panic recovered",
					zap.String("traceId", traceID),
					zap.String("path", c.Request.URL.Path),
					zap.Any("panic", rec),
				)
				response.Fail(c, errcode.Internal("服务器内部错误"))
				c.Abort()
			}
		}()
		c.Next()
	}
}

// CORS 支持跨域与凭证携带（Cookie 会话刷新必须返回具体 Origin 与 Allow-Credentials）。
func CORS(allowedOrigin string) gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if origin != "" && (allowedOrigin == "*" || strings.Contains(allowedOrigin, origin)) {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Vary", "Origin")
		} else if allowedOrigin == "*" {
			c.Header("Access-Control-Allow-Origin", "*")
		}
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Requested-With, X-Trace-Id")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// AdminAuth 校验管理端 Authorization: Bearer <accessToken>，未登录返回 HTTP 401 + B0002。
func AdminAuth(verifier port.AuthVerifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		token := ExtractBearerToken(c)
		if token == "" {
			response.Fail(c, errcode.Unauthorized("未登录或访问令牌缺失"))
			c.Abort()
			return
		}
		admin, err := verifier.VerifyAdminAccessToken(c.Request.Context(), token)
		if err != nil || admin == nil {
			response.Fail(c, errcode.Unauthorized("登录已过期，请重新登录"))
			c.Abort()
			return
		}
		c.Set(ctxKeyAdmin, admin)
		c.Next()
	}
}

// CustomerAuth 校验客户侧 Authorization: Bearer <accessToken>，未登录返回 HTTP 401 + B0002。
func CustomerAuth(verifier port.AuthVerifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		token := ExtractBearerToken(c)
		if token == "" {
			response.Fail(c, errcode.Unauthorized("未登录或访问令牌缺失"))
			c.Abort()
			return
		}
		cust, err := verifier.VerifyCustomerAccessToken(c.Request.Context(), token)
		if err != nil || cust == nil {
			response.Fail(c, errcode.Unauthorized("登录已过期，请重新登录"))
			c.Abort()
			return
		}
		c.Set(ctxKeyCustomer, cust)
		c.Next()
	}
}

func ExtractBearerToken(c *gin.Context) string {
	raw := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(raw) > 7 && strings.EqualFold(raw[:7], "Bearer ") {
		return strings.TrimSpace(raw[7:])
	}
	return ""
}

func CurrentAdmin(c *gin.Context) *port.AdminIdentity {
	if val, ok := c.Get(ctxKeyAdmin); ok {
		if admin, ok := val.(*port.AdminIdentity); ok {
			return admin
		}
	}
	return nil
}

func CurrentCustomer(c *gin.Context) *port.CustomerIdentity {
	if val, ok := c.Get(ctxKeyCustomer); ok {
		if cust, ok := val.(*port.CustomerIdentity); ok {
			return cust
		}
	}
	return nil
}
