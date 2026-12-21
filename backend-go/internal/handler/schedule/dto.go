package schedule

import (
	"time"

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
