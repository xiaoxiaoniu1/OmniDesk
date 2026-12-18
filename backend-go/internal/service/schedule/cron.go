package schedule

import (
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
)

const maxCronLength = 64

var (
	fiveFieldParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	sixFieldParser  = cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
)

// NormalizeAndValidateCron 规范化空白并校验 5 位（分）或 6 位（秒）crontab 表达式，拦截无下次触发时间的非法日期（如 2 月 31 日）。
func NormalizeAndValidateCron(rawCron string) (string, error) {
	if strings.TrimSpace(rawCron) == "" {
		return "", errcode.IllegalParam("任务时间不能为空")
	}
	fields := strings.Fields(rawCron)
	normalized := strings.Join(fields, " ")
	if len(normalized) > maxCronLength {
		return "", errcode.IllegalParam("任务时间表达式过长")
	}
	sched, err := parseCronSchedule(fields)
	if err != nil {
		return "", err
	}
	if next := sched.Next(time.Now().In(time.Local)); next.IsZero() {
		return "", errcode.IllegalParam("任务时间表达式没有可用的下一次触发时间")
	}
	return normalized, nil
}

// NextRunAt 基于基准时间 from 计算 crontab 表达式的下一次触发时间。
func NextRunAt(cronExpr string, from time.Time) (time.Time, error) {
	fields := strings.Fields(cronExpr)
	sched, err := parseCronSchedule(fields)
	if err != nil {
		return time.Time{}, err
	}
	next := sched.Next(from.In(time.Local))
	if next.IsZero() {
		return time.Time{}, errcode.IllegalParam("任务时间表达式没有可用的下一次触发时间")
	}
	return next, nil
}

func parseCronSchedule(fields []string) (cron.Schedule, error) {
	if len(fields) != 5 && len(fields) != 6 {
		return nil, errcode.IllegalParam("任务时间需为 5 位（精确到分钟）或 6 位（精确到秒）crontab 表达式")
	}
	// 兼容标准 crontab 周日写为 7 的习惯（robfig/cron 周范围 0-6）
	normalizedFields := make([]string, len(fields))
	copy(normalizedFields, fields)
	dowIdx := len(normalizedFields) - 1
	if normalizedFields[dowIdx] == "7" {
		normalizedFields[dowIdx] = "0"
	}
	expr := strings.Join(normalizedFields, " ")

	var (
		sched cron.Schedule
		err   error
	)
	if len(normalizedFields) == 5 {
		sched, err = fiveFieldParser.Parse(expr)
	} else {
		sched, err = sixFieldParser.Parse(expr)
	}
	if err != nil {
		return nil, errcode.IllegalParam("任务时间 crontab 表达式格式不正确")
	}
	return sched, nil
}
