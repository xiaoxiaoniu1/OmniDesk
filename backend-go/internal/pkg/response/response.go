package response

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
)

// Body 对应前后端约定的统一 {code, msg, data} 响应结构。
type Body struct {
	Code string `json:"code"`
	Msg  string `json:"msg"`
	Data any    `json:"data"`
}

func OK(c *gin.Context, data any) {
	c.JSON(http.StatusOK, Body{
		Code: errcode.CodeSuccess,
		Msg:  "成功",
		Data: data,
	})
}

func Fail(c *gin.Context, err error) {
	if err == nil {
		OK(c, nil)
		return
	}
	var bizErr *errcode.BizError
	if errors.As(err, &bizErr) {
		status := bizErr.HTTPStatus
		if status == 0 {
			status = http.StatusOK
		}
		c.JSON(status, Body{
			Code: bizErr.Code,
			Msg:  bizErr.Msg,
			Data: nil,
		})
		return
	}
	c.JSON(http.StatusOK, Body{
		Code: errcode.CodeUnError,
		Msg:  "系统繁忙，请稍后重试",
		Data: nil,
	})
}
