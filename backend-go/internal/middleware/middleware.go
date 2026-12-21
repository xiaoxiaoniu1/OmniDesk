package middleware

import (
	"context"
	"errors"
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
	traceHeader    = "X-Trace-Id"
)

// TraceAndRecovery 保留请求追踪号，响应已提交时不再追加错误体。
func TraceAndRecovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		traceID := strings.TrimSpace(c.GetHeader(traceHeader))
		if traceID == "" {
			traceID = ids.NewID()
		}
		c.Set(ctxKeyTraceID, traceID)
		c.Header(traceHeader, traceID)
		defer func() {
			if recover() == nil {
				return
			}
			c.Abort()
			// 路由模板不含路径实参，异常值可能包含请求正文或凭证。
			logger.L().Error("http panic recovered", zap.String("traceId", traceID), zap.String("path", c.FullPath()))
			if !c.Writer.Written() {
				response.Fail(c, errcode.Internal("服务器内部错误"))
			}
		}()
		c.Next()
	}
}

// CORS 按完整来源匹配白名单，携带凭证时回显匹配的来源。
func CORS(allowedOrigin string) gin.HandlerFunc {
	allowedOrigin = strings.TrimSpace(allowedOrigin)
	origins := make(map[string]bool)
	for origin := range strings.SplitSeq(allowedOrigin, ",") {
		origins[strings.TrimSpace(origin)] = true
	}
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		c.Writer.Header().Add("Vary", "Origin")
		switch {
		case origin != "" && (allowedOrigin == "*" || origins[origin]):
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Credentials", "true")
		case origin == "" && allowedOrigin == "*":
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

func AdminAuth(verifier port.AuthVerifier) gin.HandlerFunc {
	return authenticate(verifier, ctxKeyAdmin, port.AuthVerifier.VerifyAdminAccessToken)
}

func CustomerAuth(verifier port.AuthVerifier) gin.HandlerFunc {
	return authenticate(verifier, ctxKeyCustomer, port.AuthVerifier.VerifyCustomerAccessToken)
}

func authenticate[T any](verifier port.AuthVerifier, key string, verify func(port.AuthVerifier, context.Context, string) (*T, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		token := ExtractBearerToken(c)
		if token == "" || verifier == nil {
			c.Abort()
			response.Fail(c, errcode.Unauthorized("未登录或访问令牌缺失"))
			return
		}
		identity, err := verify(verifier, c.Request.Context(), token)
		if err != nil || identity == nil {
			c.Abort()
			var biz *errcode.BizError
			if errors.As(err, &biz) && biz != nil && biz.Code == errcode.CodeForbidden {
				response.Fail(c, biz)
			} else {
				response.Fail(c, errcode.Unauthorized("登录已过期，请重新登录"))
			}
			return
		}
		c.Set(key, identity)
		c.Next()
	}
}

func ExtractBearerToken(c *gin.Context) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(c.GetHeader("Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func CurrentAdmin(c *gin.Context) *port.AdminIdentity {
	val, _ := c.Get(ctxKeyAdmin)
	identity, _ := val.(*port.AdminIdentity)
	return identity
}

func CurrentCustomer(c *gin.Context) *port.CustomerIdentity {
	val, _ := c.Get(ctxKeyCustomer)
	identity, _ := val.(*port.CustomerIdentity)
	return identity
}
