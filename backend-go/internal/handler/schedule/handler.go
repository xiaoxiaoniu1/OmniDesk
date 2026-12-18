package schedule

import (
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	schedulesvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/schedule"
)

const (
	localDateTimeLayout   = "2006-01-02T15:04:05"
	localDateTimeMsLayout = "2006-01-02T15:04:05.000"
)

type saveTaskRequest struct {
	Cron        string `json:"cron"`
	Script      string `json:"script"`
	Description string `json:"description"`
	Status      string `json:"status"`
}

type updateStatusRequest struct {
	Status string `json:"status"`
}

type scriptResponse struct {
	Code               string `json:"code"`
	Name               string `json:"name"`
	DefaultCron        string `json:"defaultCron"`
	DefaultDescription string `json:"defaultDescription"`
}

type taskResponse struct {
	ID          string  `json:"id"`
	Cron        string  `json:"cron"`
	Script      string  `json:"script"`
	Status      string  `json:"status"`
	Description string  `json:"description"`
	NextRunAt   *string `json:"nextRunAt"`
	LastRunAt   *string `json:"lastRunAt"`
	UpdatedBy   string  `json:"updatedBy"`
	UpdatedAt   *string `json:"updatedAt"`
}

type taskLogResponse struct {
	ID         int64   `json:"id"`
	TaskID     string  `json:"taskId"`
	Script     string  `json:"script"`
	Pod        string  `json:"pod"`
	Status     string  `json:"status"`
	Result     string  `json:"result"`
	ExecutedAt *string `json:"executedAt"`
	FinishedAt *string `json:"finishedAt"`
	ElapsedMs  int64   `json:"elapsedMs"`
}

type taskLogPageResponse struct {
	Items    []taskLogResponse `json:"items"`
	Total    int64             `json:"total"`
	Page     int               `json:"page"`
	PageSize int               `json:"pageSize"`
}

// Handler 负责后台动态定时任务管理的 HTTP 入口。
type Handler struct {
	svc *schedulesvc.Service
}

// NewHandler 创建动态定时任务 HTTP 处理器。
func NewHandler(svc *schedulesvc.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes 注册受 middleware.AdminAuth 保护的定时任务管理路由。
func (h *Handler) RegisterRoutes(r gin.IRouter, verifier port.AuthVerifier) {
	group := r.Group("/api/admin/system/schedules", middleware.AdminAuth(verifier))
	group.GET("/scripts", h.ListScripts)
	group.GET("", h.ListTasks)
	group.POST("", h.CreateTask)
	group.PUT("/:taskId", h.UpdateTask)
	group.POST("/:taskId/status", h.UpdateStatus)
	group.DELETE("/:taskId", h.DeleteTask)
	group.GET("/:taskId/logs", h.ListLogs)
}

// ListScripts 处理 GET /api/admin/system/schedules/scripts。
func (h *Handler) ListScripts(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	scripts := h.svc.ListScripts()
	out := make([]scriptResponse, 0, len(scripts))
	for _, item := range scripts {
		out = append(out, scriptResponse{
			Code:               item.Code,
			Name:               item.Name,
			DefaultCron:        item.DefaultCron,
			DefaultDescription: item.DefaultDescription,
		})
	}
	response.OK(c, out)
}

// ListTasks 处理 GET /api/admin/system/schedules。
func (h *Handler) ListTasks(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	tasks, err := h.svc.ListTasks(c.Request.Context(), c.Query("status"), c.Query("keyword"))
	if err != nil {
		response.Fail(c, err)
		return
	}
	out := make([]taskResponse, 0, len(tasks))
	for _, item := range tasks {
		out = append(out, toTaskResponse(item))
	}
	response.OK(c, out)
}

// CreateTask 处理 POST /api/admin/system/schedules。
func (h *Handler) CreateTask(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	var req saveTaskRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	item, err := h.svc.CreateTask(
		c.Request.Context(),
		req.Cron,
		req.Script,
		req.Description,
		req.Status,
		operatorDisplayName(admin),
	)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toTaskResponse(*item))
}

// UpdateTask 处理 PUT /api/admin/system/schedules/:taskId。
func (h *Handler) UpdateTask(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	var req saveTaskRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	item, err := h.svc.UpdateTask(
		c.Request.Context(),
		c.Param("taskId"),
		req.Cron,
		req.Script,
		req.Description,
		req.Status,
		operatorDisplayName(admin),
	)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toTaskResponse(*item))
}

// UpdateStatus 处理 POST /api/admin/system/schedules/:taskId/status。
func (h *Handler) UpdateStatus(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	var req updateStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return
	}
	item, err := h.svc.UpdateStatus(
		c.Request.Context(),
		c.Param("taskId"),
		req.Status,
		operatorDisplayName(admin),
	)
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toTaskResponse(*item))
}

// DeleteTask 处理 DELETE /api/admin/system/schedules/:taskId。
func (h *Handler) DeleteTask(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	if err := h.svc.DeleteTask(c.Request.Context(), c.Param("taskId"), operatorDisplayName(admin)); err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, nil)
}

// ListLogs 处理 GET /api/admin/system/schedules/:taskId/logs。
func (h *Handler) ListLogs(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	page := parseQueryInt(c, "page", 1)
	pageSize := parseQueryInt(c, "pageSize", 10)
	res, err := h.svc.ListLogs(c.Request.Context(), c.Param("taskId"), page, pageSize)
	if err != nil {
		response.Fail(c, err)
		return
	}
	items := make([]taskLogResponse, 0, len(res.Items))
	for _, item := range res.Items {
		execCopy := item.ExecutedAt
		items = append(items, taskLogResponse{
			ID:         item.ID,
			TaskID:     item.TaskID,
			Script:     item.Script,
			Pod:        item.Pod,
			Status:     item.Status,
			Result:     item.Result,
			ExecutedAt: formatTimePtr(&execCopy, localDateTimeLayout),
			FinishedAt: formatTimePtr(item.FinishedAt, localDateTimeMsLayout),
			ElapsedMs:  item.ElapsedMs,
		})
	}
	response.OK(c, taskLogPageResponse{
		Items:    items,
		Total:    res.Total,
		Page:     res.Page,
		PageSize: res.PageSize,
	})
}

func requireAdmin(c *gin.Context) (*port.AdminIdentity, bool) {
	admin := middleware.CurrentAdmin(c)
	if admin == nil {
		response.Fail(c, errcode.Unauthorized("请先登录"))
		return nil, false
	}
	if admin.Access != "admin" {
		response.Fail(c, errcode.Forbidden("仅管理员可管理定时任务"))
		return nil, false
	}
	return admin, true
}

func operatorDisplayName(admin *port.AdminIdentity) string {
	if name := strings.TrimSpace(admin.Nickname); name != "" {
		return name
	}
	return admin.UserID
}

func toTaskResponse(item schedulesvc.TaskItem) taskResponse {
	updatedCopy := item.UpdatedAt
	return taskResponse{
		ID:          item.TaskID,
		Cron:        item.Cron,
		Script:      item.Script,
		Status:      item.Status,
		Description: item.Description,
		NextRunAt:   formatTimePtr(item.NextRunAt, localDateTimeLayout),
		LastRunAt:   formatTimePtr(item.LastRunAt, localDateTimeLayout),
		UpdatedBy:   item.UpdatedBy,
		UpdatedAt:   formatTimePtr(&updatedCopy, localDateTimeLayout),
	}
}

func formatTimePtr(t *time.Time, layout string) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.In(time.Local).Format(layout)
	return &s
}

func parseQueryInt(c *gin.Context, key string, fallback int) int {
	raw := strings.TrimSpace(c.Query(key))
	if raw == "" {
		return fallback
	}
	val, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return val
}
