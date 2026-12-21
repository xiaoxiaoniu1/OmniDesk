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
	var biz *errcode.BizError
	if !errors.As(err, &biz) || biz == nil || biz.Code == "" {
		biz = errcode.Internal("")
	}
	status := biz.HTTPStatus
	if status < 100 || status > 599 || biz.Code == errcode.CodeUnauthorized || biz.Code == errcode.CodeForbidden {
		status = errcode.New(biz.Code, biz.Msg).HTTPStatus
	}
	c.JSON(status, Body{Code: biz.Code, Msg: biz.Msg})
}
