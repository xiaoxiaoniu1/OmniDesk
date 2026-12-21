package response_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
)

func TestFail(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		status    int
		code, msg string
	}{
		{"nil", nil, 200, "0000", "成功"},
		{"invalid", errcode.IllegalParam("参数错误"), 200, "B0001", "参数错误"},
		{"expired", fmt.Errorf("auth: %w", errcode.Unauthorized("")), 401, "B0002", "未登录或登录已过期"},
		{"forbidden", errors.Join(errors.New("private"), errcode.Forbidden("")), 403, "B0004", "无权访问该资源"},
		{"missing status", &errcode.BizError{Code: "B0002", Msg: "未登录"}, 401, "B0002", "未登录"},
		{"custom", &errcode.BizError{Code: "CUSTOM", HTTPStatus: http.StatusConflict, Msg: "冲突"}, 409, "CUSTOM", "冲突"},
		{"internal", errors.New("private"), 200, "B0003", "系统繁忙，请稍后重试"},
		{"typed nil", (*errcode.BizError)(nil), 200, "B0003", "系统繁忙，请稍后重试"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			response.Fail(c, tc.err)
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			data, exists := body["data"]
			if w.Code != tc.status || len(body) != 3 || body["code"] != tc.code || body["msg"] != tc.msg || !exists || data != nil {
				t.Fatalf("got %d %v", w.Code, body)
			}
		})
	}
}
