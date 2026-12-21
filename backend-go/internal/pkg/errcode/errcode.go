package errcode

import (
	"cmp"
	"net/http"
)

// 统一业务码，前后端（管理端与客户端）严格共用同一套码值。
const (
	CodeSuccess          = "0000"
	CodeIllegalParameter = "B0001"
	CodeUnauthorized     = "B0002"
	CodeUnError          = "B0003"
	CodeForbidden        = "B0004"
)

// BizError 表示可映射为统一 Response 与 HTTP 状态码的业务异常。
type BizError struct {
	Code       string
	Msg        string
	HTTPStatus int
}

func (e *BizError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return "[" + e.Code + "] " + e.Msg
}

func New(code, msg string) *BizError {
	status := http.StatusOK
	switch code {
	case CodeUnauthorized:
		status = http.StatusUnauthorized
	case CodeForbidden:
		status = http.StatusForbidden
	}
	return &BizError{Code: code, Msg: msg, HTTPStatus: status}
}

func IllegalParam(msg string) *BizError {
	return New(CodeIllegalParameter, msg)
}

func Unauthorized(msg string) *BizError {
	return New(CodeUnauthorized, cmp.Or(msg, "未登录或登录已过期"))
}

func Forbidden(msg string) *BizError {
	return New(CodeForbidden, cmp.Or(msg, "无权访问该资源"))
}

func Internal(msg string) *BizError {
	return New(CodeUnError, cmp.Or(msg, "系统繁忙，请稍后重试"))
}
