package errcode

import (
	"fmt"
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
	return fmt.Sprintf("[%s] %s", e.Code, e.Msg)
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
	return &BizError{Code: CodeIllegalParameter, Msg: msg, HTTPStatus: http.StatusOK}
}

func Unauthorized(msg string) *BizError {
	if msg == "" {
		msg = "未登录或登录已过期"
	}
	return &BizError{Code: CodeUnauthorized, Msg: msg, HTTPStatus: http.StatusUnauthorized}
}

func Forbidden(msg string) *BizError {
	if msg == "" {
		msg = "无权访问该资源"
	}
	return &BizError{Code: CodeForbidden, Msg: msg, HTTPStatus: http.StatusForbidden}
}

func Internal(msg string) *BizError {
	if msg == "" {
		msg = "系统繁忙，请稍后重试"
	}
	return &BizError{Code: CodeUnError, Msg: msg, HTTPStatus: http.StatusOK}
}
