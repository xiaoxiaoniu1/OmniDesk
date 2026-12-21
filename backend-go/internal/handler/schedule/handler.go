package schedule

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/middleware"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/response"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	schedulesvc "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/schedule"
)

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
	h.saveTask(c, false)
}

// UpdateTask 处理 PUT /api/admin/system/schedules/:taskId。
func (h *Handler) UpdateTask(c *gin.Context) {
	h.saveTask(c, true)
}

func (h *Handler) saveTask(c *gin.Context, update bool) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	var req saveTaskRequest
	if !bind(c, &req) {
		return
	}
	ctx, operator := c.Request.Context(), operatorDisplayName(admin)
	var item *schedulesvc.TaskItem
	var err error
	if update {
		item, err = h.svc.UpdateTask(ctx, c.Param("taskId"), req.Cron, req.Script, req.Description, req.Status, operator)
	} else {
		item, err = h.svc.CreateTask(ctx, req.Cron, req.Script, req.Description, req.Status, operator)
	}
	respondTask(c, item, err)
}

func respondTask(c *gin.Context, item *schedulesvc.TaskItem, err error) {
	if err != nil {
		response.Fail(c, err)
		return
	}
	response.OK(c, toTaskResponse(*item))
}

func bind(c *gin.Context, dst any) bool {
	if err := c.ShouldBindJSON(dst); err != nil {
		response.Fail(c, errcode.IllegalParam("请求参数格式不正确"))
		return false
	}
	return true
}

// UpdateStatus 处理 POST /api/admin/system/schedules/:taskId/status。
func (h *Handler) UpdateStatus(c *gin.Context) {
	admin, ok := requireAdmin(c)
	if !ok {
		return
	}
	var req updateStatusRequest
	if !bind(c, &req) {
		return
	}
	item, err := h.svc.UpdateStatus(
		c.Request.Context(),
		c.Param("taskId"),
		req.Status,
		operatorDisplayName(admin),
	)
	respondTask(c, item, err)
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
