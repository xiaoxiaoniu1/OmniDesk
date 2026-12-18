package schedule

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	schedulesvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/schedule"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type stubAuthVerifier struct{}

func (stubAuthVerifier) VerifyAdminAccessToken(_ context.Context, token string) (*port.AdminIdentity, error) {
	if token == "admin-tok" {
		return &port.AdminIdentity{UserID: "u_admin", Nickname: "系统管理员", Access: "admin"}, nil
	}
	if token == "staff-tok" {
		return &port.AdminIdentity{UserID: "u_staff", Nickname: "普通坐席", Access: "staff"}, nil
	}
	return nil, errcode.Unauthorized("invalid")
}

func (stubAuthVerifier) VerifyCustomerAccessToken(_ context.Context, _ string) (*port.CustomerIdentity, error) {
	return nil, errcode.Unauthorized("invalid")
}

type stubJob struct{}

func (stubJob) ScriptCode() string                    { return "demo_cleanup" }
func (stubJob) DisplayName() string                   { return "示例清理脚本" }
func (stubJob) DefaultCron() string                   { return "*/5 * * * *" }
func (stubJob) DefaultDescription() string            { return "每 5 分钟清理临时数据" }
func (stubJob) Execute(context.Context) (string, error) { return "", nil }

func TestScheduleHTTPHandlers(t *testing.T) {
	env := testutil.NewEnv(t)
	svc := schedulesvc.NewService(env.DB, stubJob{})
	h := NewHandler(svc)
	r := gin.New()
	h.RegisterRoutes(r, stubAuthVerifier{})

	// 1. 鉴权校验
	if w := doScheduleReq(r, http.MethodGet, "/api/admin/system/schedules", nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
	if w := doScheduleReq(r, http.MethodGet, "/api/admin/system/schedules", nil, "staff-tok"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", w.Code)
	}

	// 2. GET /scripts
	wScripts := doScheduleReq(r, http.MethodGet, "/api/admin/system/schedules/scripts", nil, "admin-tok")
	if wScripts.Code != http.StatusOK {
		t.Fatalf("GET scripts status=%d body=%s", wScripts.Code, wScripts.Body.String())
	}

	// 3. POST 创建任务 -> PUT 编辑任务 -> POST 切换状态 -> GET 日志 -> DELETE 删除
	wCreate := doScheduleReq(r, http.MethodPost, "/api/admin/system/schedules", map[string]any{
		"cron":        "*/10 * * * *",
		"script":      "demo_cleanup",
		"description": "新建任务说明",
		"status":      "ENABLED",
	}, "admin-tok")
	if wCreate.Code != http.StatusOK {
		t.Fatalf("POST task status=%d body=%s", wCreate.Code, wCreate.Body.String())
	}
	var taskBody struct {
		Code string `json:"code"`
		Data struct {
			ID        string  `json:"id"`
			Cron      string  `json:"cron"`
			Script    string  `json:"script"`
			Status    string  `json:"status"`
			NextRunAt *string `json:"nextRunAt"`
			UpdatedBy string  `json:"updatedBy"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wCreate.Body.Bytes(), &taskBody)
	if taskBody.Code != errcode.CodeSuccess || taskBody.Data.ID == "" || taskBody.Data.NextRunAt == nil || taskBody.Data.UpdatedBy != "系统管理员" {
		t.Fatalf("unexpected create task response: %s", wCreate.Body.String())
	}
	taskID := taskBody.Data.ID

	// PUT 编辑为 6 位 cron
	wUpdate := doScheduleReq(r, http.MethodPut, "/api/admin/system/schedules/"+taskID, map[string]any{
		"cron":        "*/30 * * * * *",
		"script":      "demo_cleanup",
		"description": "改为每 30 秒",
		"status":      "ENABLED",
	}, "admin-tok")
	_ = json.Unmarshal(wUpdate.Body.Bytes(), &taskBody)
	if wUpdate.Code != http.StatusOK || taskBody.Data.Cron != "*/30 * * * * *" {
		t.Fatalf("PUT task failed: %s", wUpdate.Body.String())
	}

	// POST /:taskId/status 切换 DISABLED
	wStatus := doScheduleReq(r, http.MethodPost, "/api/admin/system/schedules/"+taskID+"/status", map[string]any{
		"status": "DISABLED",
	}, "admin-tok")
	_ = json.Unmarshal(wStatus.Body.Bytes(), &taskBody)
	if wStatus.Code != http.StatusOK || taskBody.Data.Status != "DISABLED" || taskBody.Data.NextRunAt != nil {
		t.Fatalf("POST status failed: %s", wStatus.Body.String())
	}

	// GET /:taskId/logs
	wLogs := doScheduleReq(r, http.MethodGet, "/api/admin/system/schedules/"+taskID+"/logs?page=1&pageSize=10", nil, "admin-tok")
	if wLogs.Code != http.StatusOK {
		t.Fatalf("GET logs failed: %s", wLogs.Body.String())
	}

	// DELETE /:taskId
	wDel := doScheduleReq(r, http.MethodDelete, "/api/admin/system/schedules/"+taskID, nil, "admin-tok")
	if wDel.Code != http.StatusOK {
		t.Fatalf("DELETE task failed: %s", wDel.Body.String())
	}
}

func doScheduleReq(r http.Handler, method, path string, payload any, token string) *httptest.ResponseRecorder {
	var buf []byte
	if payload != nil {
		buf, _ = json.Marshal(payload)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(buf))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
