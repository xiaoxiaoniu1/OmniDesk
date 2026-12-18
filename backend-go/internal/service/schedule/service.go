package schedule

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	StatusEnabled  = "ENABLED"
	StatusDisabled = "DISABLED"

	LogStatusSuccess = "SUCCESS"
	LogStatusFailed  = "FAILED"

	maxDescriptionLength = 512
	maxPageSize          = 100
	defaultPollInterval  = 1 * time.Second
	defaultDispatchBatch = 20
	defaultWorkerPoolCap = 4
	defaultRetentionDays = 30
	logPurgeBatchSize    = 500
	logPurgeMaxRounds    = 5
	resultTimeLayout     = "15:04:05.000"
)

// ScriptItem 表示已注册的可选定时任务脚本。
type ScriptItem struct {
	Code               string
	Name               string
	DefaultCron        string
	DefaultDescription string
}

// TaskItem 表示定时任务配置视图。
type TaskItem struct {
	TaskID      string
	Cron        string
	Script      string
	Status      string
	Description string
	NextRunAt   *time.Time
	LastRunAt   *time.Time
	UpdatedBy   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// TaskLogItem 表示单条定时任务执行日志。
type TaskLogItem struct {
	ID         int64
	TaskID     string
	Script     string
	Pod        string
	Status     string
	Result     string
	ExecutedAt time.Time
	FinishedAt *time.Time
	ElapsedMs  int64
}

// TaskLogPage 表示分页后的任务执行日志结果。
type TaskLogPage struct {
	Items    []TaskLogItem
	Total    int64
	Page     int
	PageSize int
}

// Service 管理动态定时任务注册表、持久化配置、执行记录及后台抢占调度循环。
type Service struct {
	db               *gorm.DB
	isSQLite         bool
	sqliteMu         sync.Mutex
	handlersMu       sync.RWMutex
	handlers         map[string]port.ScheduleHandler
	pollInterval     time.Duration
	dispatchBatch    int
	logRetentionDays int
	podName          string
	workerSem        chan struct{}
}

// NewService 创建动态定时任务服务并注册传入的内置脚本处理器。
func NewService(db *gorm.DB, handlers ...port.ScheduleHandler) *Service {
	isSQLite := db != nil && db.Dialector != nil && db.Dialector.Name() == "sqlite"
	s := &Service{
		db:               db,
		isSQLite:         isSQLite,
		handlers:         make(map[string]port.ScheduleHandler, len(handlers)),
		pollInterval:     defaultPollInterval,
		dispatchBatch:    defaultDispatchBatch,
		logRetentionDays: defaultRetentionDays,
		podName:          resolvePodName(),
		workerSem:        make(chan struct{}, defaultWorkerPoolCap),
	}
	for _, h := range handlers {
		s.RegisterHandler(h)
	}
	return s
}

// RegisterHandler 动态注册一个任务脚本处理器。
func (s *Service) RegisterHandler(h port.ScheduleHandler) {
	if h == nil || strings.TrimSpace(h.ScriptCode()) == "" {
		return
	}
	s.handlersMu.Lock()
	s.handlers[strings.TrimSpace(h.ScriptCode())] = h
	s.handlersMu.Unlock()
}

// SetPollInterval 调整后台扫描到期任务的轮询间隔（主要用于测试加速）。
func (s *Service) SetPollInterval(d time.Duration) {
	if d > 0 {
		s.pollInterval = d
	}
}

// SetLogRetentionDays 设置执行日志保留天数（<=0 关闭自动清理）。
func (s *Service) SetLogRetentionDays(days int) {
	s.logRetentionDays = days
}

// SetPodName 覆盖当前实例节点标识。
func (s *Service) SetPodName(pod string) {
	if trimmed := strings.TrimSpace(pod); trimmed != "" {
		s.podName = trimmed
	}
}

// ParseStatus 解析并校验定时任务启停状态。
func ParseStatus(raw string) (string, error) {
	trimmed := strings.ToUpper(strings.TrimSpace(raw))
	if trimmed == "" {
		return "", errcode.IllegalParam("任务状态不能为空")
	}
	switch trimmed {
	case StatusEnabled, StatusDisabled:
		return trimmed, nil
	default:
		return "", errcode.IllegalParam("不支持的任务状态")
	}
}

// SeedBuiltInTasksIfEmpty 当 schedule_task 表为空时，按确定性 task_id 幂等种子化全部已注册内置任务。
func (s *Service) SeedBuiltInTasksIfEmpty(ctx context.Context) error {
	handlers := s.sortedHandlers()
	if len(handlers) == 0 {
		return nil
	}

	s.lockIfSQLite()
	defer s.unlockIfSQLite()

	var count int64
	if err := s.db.WithContext(ctx).Model(&model.ScheduleTask{}).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	now := time.Now().In(time.Local)
	seeded := 0
	for _, h := range handlers {
		cronExpr, err := NormalizeAndValidateCron(h.DefaultCron())
		if err != nil {
			logger.L().Warn("内置定时任务默认 cron 非法，跳过种子化",
				zap.String("script", h.ScriptCode()),
				zap.Error(err),
			)
			continue
		}
		next, err := NextRunAt(cronExpr, now)
		if err != nil {
			continue
		}
		desc, err := sanitizeDescription(h.DefaultDescription())
		if err != nil {
			desc = ""
		}
		row := model.ScheduleTask{
			TaskID:      BuiltInTaskID(h.ScriptCode()),
			Cron:        cronExpr,
			Script:      h.ScriptCode(),
			Status:      StatusEnabled,
			Description: desc,
			NextRunAt:   &next,
			LastRunAt:   nil,
			UpdatedBy:   "系统内置",
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		res := s.db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "task_id"}},
			DoNothing: true,
		}).Create(&row)
		if res.Error == nil && res.RowsAffected > 0 {
			seeded++
		}
	}
	if seeded > 0 {
		logger.L().Info("内置定时任务已初始化", zap.Int("count", seeded))
	}
	return nil
}

// Start 启动后台定时任务轮询分发与过期日志清理循环，在 ctx 取消时优雅退出。
func (s *Service) Start(ctx context.Context) {
	pollTicker := time.NewTicker(s.pollInterval)
	purgeTicker := time.NewTicker(1 * time.Hour)
	go func() {
		defer pollTicker.Stop()
		defer purgeTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pollTicker.C:
				s.DispatchOnce(ctx)
			case <-purgeTicker.C:
				_, _ = s.PurgeExpiredLogs(ctx)
			}
		}
	}()
}

// DispatchOnce 扫描当前到期且开启的任务，通过数据库乐观更新抢占执行权并记录执行日志。
func (s *Service) DispatchOnce(ctx context.Context) int {
	now := time.Now().In(time.Local)
	dueTasks, err := s.listDueEnabled(ctx, now)
	if err != nil || len(dueTasks) == 0 {
		return 0
	}

	claimedCount := 0
	for _, task := range dueTasks {
		if task.NextRunAt == nil {
			continue
		}
		nextRun, err := NextRunAt(task.Cron, now)
		if err != nil {
			logger.L().Warn("定时任务表达式无法计算下次触发时间",
				zap.String("taskId", task.TaskID),
				zap.String("script", task.Script),
			)
			continue
		}
		if !s.tryClaimExecution(ctx, task.TaskID, *task.NextRunAt, nextRun, now) {
			continue
		}
		claimedCount++
		tCopy := task
		if s.isSQLite {
			// 内存 SQLite 单连接池下同步执行，防止并发打开第二个空白 :memory: 连接
			s.runClaimedTask(ctx, tCopy, now)
		} else {
			select {
			case s.workerSem <- struct{}{}:
				go func() {
					defer func() { <-s.workerSem }()
					s.runClaimedTask(ctx, tCopy, now)
				}()
			default:
				s.recordDispatchFailure(ctx, tCopy, now, errors.New("调度执行池已满"))
			}
		}
	}
	return claimedCount
}

// ListScripts 返回按脚本编码字典序排列的全部已注册定时任务脚本。
func (s *Service) ListScripts() []ScriptItem {
	handlers := s.sortedHandlers()
	out := make([]ScriptItem, 0, len(handlers))
	for _, h := range handlers {
		out = append(out, ScriptItem{
			Code:               h.ScriptCode(),
			Name:               h.DisplayName(),
			DefaultCron:        h.DefaultCron(),
			DefaultDescription: h.DefaultDescription(),
		})
	}
	return out
}

// ListTasks 按可选状态与关键词（匹配 script 或 description，带 LIKE 转义）查询任务列表。
func (s *Service) ListTasks(ctx context.Context, rawStatus, rawKeyword string) ([]TaskItem, error) {
	var parsedStatus string
	if strings.TrimSpace(rawStatus) != "" {
		st, err := ParseStatus(rawStatus)
		if err != nil {
			return nil, err
		}
		parsedStatus = st
	}

	s.lockIfSQLite()
	defer s.unlockIfSQLite()

	q := s.db.WithContext(ctx).Model(&model.ScheduleTask{})
	if parsedStatus != "" {
		q = q.Where("status = ?", parsedStatus)
	}
	if kw := strings.TrimSpace(rawKeyword); kw != "" {
		escaped := "%" + escapeLike(kw) + "%"
		q = q.Where("(script LIKE ? ESCAPE '\\' OR description LIKE ? ESCAPE '\\')", escaped, escaped)
	}

	var rows []model.ScheduleTask
	if err := q.Order("updated_at DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, errcode.Internal("查询定时任务列表失败")
	}
	out := make([]TaskItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, toTaskItem(r))
	}
	return out, nil
}

// CreateTask 校验并新增一条动态定时任务。
func (s *Service) CreateTask(ctx context.Context, rawCron, rawScript, rawDesc, rawStatus, operatorName string) (*TaskItem, error) {
	normalizedCron, err := NormalizeAndValidateCron(rawCron)
	if err != nil {
		return nil, err
	}
	handler, err := s.requireHandler(rawScript)
	if err != nil {
		return nil, err
	}
	status := StatusEnabled
	if strings.TrimSpace(rawStatus) != "" {
		status, err = ParseStatus(rawStatus)
		if err != nil {
			return nil, err
		}
	} else {
		return nil, errcode.IllegalParam("任务状态不能为空")
	}
	desc, err := sanitizeDescription(rawDesc)
	if err != nil {
		return nil, err
	}

	now := time.Now().In(time.Local)
	var nextRunPtr *time.Time
	if status == StatusEnabled {
		next, err := NextRunAt(normalizedCron, now)
		if err != nil {
			return nil, err
		}
		nextRunPtr = &next
	}

	row := model.ScheduleTask{
		TaskID:      ids.NewID(),
		Cron:        normalizedCron,
		Script:      handler.ScriptCode(),
		Status:      status,
		Description: desc,
		NextRunAt:   nextRunPtr,
		LastRunAt:   nil,
		UpdatedBy:   sanitizeOperator(operatorName),
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	s.lockIfSQLite()
	err = s.db.WithContext(ctx).Create(&row).Error
	s.unlockIfSQLite()
	if err != nil {
		return nil, errcode.Internal("创建定时任务失败")
	}

	logger.L().Info("定时任务已创建",
		zap.String("taskId", row.TaskID),
		zap.String("script", row.Script),
		zap.String("status", row.Status),
	)
	item := toTaskItem(row)
	return &item, nil
}

// UpdateTask 编辑既有定时任务并立即重算下次计划触发时间。
func (s *Service) UpdateTask(ctx context.Context, taskID, rawCron, rawScript, rawDesc, rawStatus, operatorName string) (*TaskItem, error) {
	existing, err := s.requireExistingTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	normalizedCron, err := NormalizeAndValidateCron(rawCron)
	if err != nil {
		return nil, err
	}
	handler, err := s.requireHandler(rawScript)
	if err != nil {
		return nil, err
	}
	status, err := ParseStatus(rawStatus)
	if err != nil {
		return nil, err
	}
	desc, err := sanitizeDescription(rawDesc)
	if err != nil {
		return nil, err
	}

	now := time.Now().In(time.Local)
	var nextRunPtr *time.Time
	if status == StatusEnabled {
		next, err := NextRunAt(normalizedCron, now)
		if err != nil {
			return nil, err
		}
		nextRunPtr = &next
	}
	op := sanitizeOperator(operatorName)

	s.lockIfSQLite()
	err = s.db.WithContext(ctx).Model(&model.ScheduleTask{}).
		Where("task_id = ?", existing.TaskID).
		Updates(map[string]any{
			"cron":        normalizedCron,
			"script":      handler.ScriptCode(),
			"status":      status,
			"description": desc,
			"next_run_at": nextRunPtr,
			"updated_by":  op,
			"updated_at":  now,
		}).Error
	s.unlockIfSQLite()
	if err != nil {
		return nil, errcode.Internal("更新定时任务失败")
	}

	existing.Cron = normalizedCron
	existing.Script = handler.ScriptCode()
	existing.Status = status
	existing.Description = desc
	existing.NextRunAt = nextRunPtr
	existing.UpdatedBy = op
	existing.UpdatedAt = now

	logger.L().Info("定时任务已更新",
		zap.String("taskId", existing.TaskID),
		zap.String("script", existing.Script),
		zap.String("status", existing.Status),
	)
	item := toTaskItem(*existing)
	return &item, nil
}

// UpdateStatus 切换定时任务的开启/关闭状态。
func (s *Service) UpdateStatus(ctx context.Context, taskID, rawStatus, operatorName string) (*TaskItem, error) {
	status, err := ParseStatus(rawStatus)
	if err != nil {
		return nil, err
	}
	existing, err := s.requireExistingTask(ctx, taskID)
	if err != nil {
		return nil, err
	}

	now := time.Now().In(time.Local)
	var nextRunPtr *time.Time
	if status == StatusEnabled {
		next, err := NextRunAt(existing.Cron, now)
		if err != nil {
			return nil, err
		}
		nextRunPtr = &next
	}
	op := sanitizeOperator(operatorName)

	s.lockIfSQLite()
	err = s.db.WithContext(ctx).Model(&model.ScheduleTask{}).
		Where("task_id = ?", existing.TaskID).
		Updates(map[string]any{
			"status":      status,
			"next_run_at": nextRunPtr,
			"updated_by":  op,
			"updated_at":  now,
		}).Error
	s.unlockIfSQLite()
	if err != nil {
		return nil, errcode.Internal("切换定时任务状态失败")
	}

	existing.Status = status
	existing.NextRunAt = nextRunPtr
	existing.UpdatedBy = op
	existing.UpdatedAt = now

	logger.L().Info("定时任务状态已切换",
		zap.String("taskId", existing.TaskID),
		zap.String("script", existing.Script),
		zap.String("status", existing.Status),
	)
	item := toTaskItem(*existing)
	return &item, nil
}

// DeleteTask 删除一条定时任务配置。
func (s *Service) DeleteTask(ctx context.Context, taskID, operatorName string) error {
	existing, err := s.requireExistingTask(ctx, taskID)
	if err != nil {
		return err
	}
	s.lockIfSQLite()
	res := s.db.WithContext(ctx).Where("task_id = ?", existing.TaskID).Delete(&model.ScheduleTask{})
	s.unlockIfSQLite()
	if res.Error != nil {
		return errcode.Internal("删除定时任务失败")
	}
	if res.RowsAffected == 0 {
		return errcode.IllegalParam("定时任务不存在或已被删除")
	}
	logger.L().Info("定时任务已删除",
		zap.String("taskId", existing.TaskID),
		zap.String("script", existing.Script),
		zap.String("operator", sanitizeOperator(operatorName)),
	)
	return nil
}

// ListLogs 分页查询指定定时任务的执行历史日志。
func (s *Service) ListLogs(ctx context.Context, taskID string, page, pageSize int) (*TaskLogPage, error) {
	existing, err := s.requireExistingTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	safePage := page
	if safePage < 1 {
		safePage = 1
	}
	safeSize := pageSize
	if safeSize < 1 {
		safeSize = 1
	}
	if safeSize > maxPageSize {
		safeSize = maxPageSize
	}

	s.lockIfSQLite()
	defer s.unlockIfSQLite()

	var total int64
	if err := s.db.WithContext(ctx).Model(&model.ScheduleTaskLog{}).
		Where("task_id = ?", existing.TaskID).
		Count(&total).Error; err != nil {
		return nil, errcode.Internal("查询定时任务日志总数失败")
	}
	items := make([]TaskLogItem, 0)
	if total > 0 {
		var rows []model.ScheduleTaskLog
		offset := (safePage - 1) * safeSize
		if err := s.db.WithContext(ctx).
			Where("task_id = ?", existing.TaskID).
			Order("id DESC").
			Offset(offset).
			Limit(safeSize).
			Find(&rows).Error; err != nil {
			return nil, errcode.Internal("查询定时任务执行日志失败")
		}
		for _, r := range rows {
			items = append(items, toLogItem(r))
		}
	}
	return &TaskLogPage{
		Items:    items,
		Total:    total,
		Page:     safePage,
		PageSize: safeSize,
	}, nil
}

// PurgeExpiredLogs 按保留天数分批清理过期执行日志。
func (s *Service) PurgeExpiredLogs(ctx context.Context) (int64, error) {
	if s.logRetentionDays <= 0 {
		return 0, nil
	}
	before := time.Now().In(time.Local).AddDate(0, 0, -s.logRetentionDays)
	var total int64

	s.lockIfSQLite()
	defer s.unlockIfSQLite()

	for round := 0; round < logPurgeMaxRounds; round++ {
		var idsToDelete []int64
		if err := s.db.WithContext(ctx).Model(&model.ScheduleTaskLog{}).
			Where("executed_at < ?", before).
			Order("id ASC").
			Limit(logPurgeBatchSize).
			Pluck("id", &idsToDelete).Error; err != nil {
			return total, err
		}
		if len(idsToDelete) == 0 {
			break
		}
		res := s.db.WithContext(ctx).Where("id IN ?", idsToDelete).Delete(&model.ScheduleTaskLog{})
		if res.Error != nil {
			return total, res.Error
		}
		total += res.RowsAffected
		if len(idsToDelete) < logPurgeBatchSize {
			break
		}
	}
	return total, nil
}

// BuiltInTaskID 生成内置定时任务的确定性 32 位 MD5 主键（保证多实例启动幂等）。
func BuiltInTaskID(scriptCode string) string {
	sum := md5.Sum([]byte("builtin-schedule:" + scriptCode))
	return hex.EncodeToString(sum[:])
}

func (s *Service) listDueEnabled(ctx context.Context, now time.Time) ([]model.ScheduleTask, error) {
	s.lockIfSQLite()
	defer s.unlockIfSQLite()

	var rows []model.ScheduleTask
	err := s.db.WithContext(ctx).
		Where("status = ? AND next_run_at IS NOT NULL AND next_run_at <= ?", StatusEnabled, now).
		Order("next_run_at ASC, id ASC").
		Limit(s.dispatchBatch).
		Find(&rows).Error
	return rows, err
}

func (s *Service) tryClaimExecution(ctx context.Context, taskID string, expectedNextRun, newNextRun, lastRun time.Time) bool {
	s.lockIfSQLite()
	defer s.unlockIfSQLite()

	res := s.db.WithContext(ctx).Model(&model.ScheduleTask{}).
		Where("task_id = ? AND status = ? AND next_run_at = ?", taskID, StatusEnabled, expectedNextRun).
		Updates(map[string]any{
			"next_run_at": newNextRun,
			"last_run_at": lastRun,
		})
	return res.Error == nil && res.RowsAffected > 0
}

func (s *Service) runClaimedTask(ctx context.Context, task model.ScheduleTask, start time.Time) {
	s.handlersMu.RLock()
	handler := s.handlers[task.Script]
	s.handlersMu.RUnlock()

	var (
		status     string
		resultText string
		finishedAt time.Time
	)

	func() {
		defer func() {
			if rec := recover(); rec != nil {
				finishedAt = time.Now().In(time.Local)
				status = LogStatusFailed
				resultText = fmt.Sprintf("%s(任务执行失败: panic: %v)", finishedAt.Format(resultTimeLayout), rec)
			}
		}()

		if handler == nil {
			finishedAt = time.Now().In(time.Local)
			status = LogStatusFailed
			resultText = fmt.Sprintf("%s(任务执行失败: 未找到已注册的任务脚本: %s)", finishedAt.Format(resultTimeLayout), task.Script)
			return
		}

		msg, err := handler.Execute(ctx)
		finishedAt = time.Now().In(time.Local)
		if err != nil {
			status = LogStatusFailed
			resultText = fmt.Sprintf("%s(任务执行失败: %s)", finishedAt.Format(resultTimeLayout), summarizeError(err))
			return
		}
		status = LogStatusSuccess
		if trimmed := strings.TrimSpace(msg); trimmed != "" {
			resultText = fmt.Sprintf("%s(任务正常结束，未发现error: %s)", finishedAt.Format(resultTimeLayout), trimmed)
		} else {
			resultText = fmt.Sprintf("%s(任务正常结束，未发现error)", finishedAt.Format(resultTimeLayout))
		}
	}()

	s.persistLog(ctx, task, start, finishedAt, status, resultText)
}

func (s *Service) recordDispatchFailure(ctx context.Context, task model.ScheduleTask, start time.Time, cause error) {
	finishedAt := time.Now().In(time.Local)
	resultText := fmt.Sprintf("%s(任务分发失败: %s)", finishedAt.Format(resultTimeLayout), summarizeError(cause))
	s.persistLog(ctx, task, start, finishedAt, LogStatusFailed, resultText)
}

func (s *Service) persistLog(ctx context.Context, task model.ScheduleTask, start, finishedAt time.Time, status, result string) {
	elapsed := finishedAt.Sub(start).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	pod := strings.TrimSpace(s.podName)
	if pod == "" {
		pod = "local-instance"
	}
	finCopy := finishedAt
	logRow := model.ScheduleTaskLog{
		TaskID:     task.TaskID,
		Script:     task.Script,
		Pod:        pod,
		Status:     status,
		Result:     result,
		ExecutedAt: start,
		FinishedAt: &finCopy,
		ElapsedMs:  elapsed,
	}

	s.lockIfSQLite()
	err := s.db.WithContext(context.WithoutCancel(ctx)).Create(&logRow).Error
	s.unlockIfSQLite()
	if err != nil {
		logger.L().Warn("定时任务执行记录落库失败",
			zap.String("taskId", task.TaskID),
			zap.String("script", task.Script),
			zap.Error(err),
		)
	}
}

func (s *Service) requireHandler(rawScript string) (port.ScheduleHandler, error) {
	code := strings.TrimSpace(rawScript)
	if code == "" {
		return nil, errcode.IllegalParam("任务脚本不能为空")
	}
	s.handlersMu.RLock()
	h, ok := s.handlers[code]
	s.handlersMu.RUnlock()
	if !ok || h == nil {
		return nil, errcode.IllegalParam("不存在的任务脚本，请从已注册脚本中选择")
	}
	return h, nil
}

func (s *Service) requireExistingTask(ctx context.Context, taskID string) (*model.ScheduleTask, error) {
	trimmed := strings.TrimSpace(taskID)
	if trimmed == "" {
		return nil, errcode.IllegalParam("定时任务编号不能为空")
	}
	s.lockIfSQLite()
	var row model.ScheduleTask
	err := s.db.WithContext(ctx).Where("task_id = ?", trimmed).First(&row).Error
	s.unlockIfSQLite()
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errcode.IllegalParam("定时任务不存在")
	}
	if err != nil {
		return nil, errcode.Internal("查询定时任务失败")
	}
	return &row, nil
}

func (s *Service) sortedHandlers() []port.ScheduleHandler {
	s.handlersMu.RLock()
	list := make([]port.ScheduleHandler, 0, len(s.handlers))
	for _, h := range s.handlers {
		list = append(list, h)
	}
	s.handlersMu.RUnlock()
	sort.Slice(list, func(i, j int) bool {
		return list[i].ScriptCode() < list[j].ScriptCode()
	})
	return list
}

func (s *Service) lockIfSQLite() {
	if s.isSQLite {
		s.sqliteMu.Lock()
	}
}

func (s *Service) unlockIfSQLite() {
	if s.isSQLite {
		s.sqliteMu.Unlock()
	}
}

func sanitizeDescription(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) > maxDescriptionLength {
		return "", errcode.IllegalParam("任务说明不能超过 512 个字符")
	}
	return trimmed, nil
}

func sanitizeOperator(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "管理员"
	}
	runes := []rune(trimmed)
	if len(runes) > 64 {
		return string(runes[:64])
	}
	return trimmed
}

func summarizeError(err error) string {
	if err == nil {
		return "unknown"
	}
	cleaned := strings.Join(strings.Fields(err.Error()), " ")
	runes := []rune(cleaned)
	if len(runes) > 240 {
		cleaned = string(runes[:240]) + "..."
	}
	return cleaned
}

func escapeLike(raw string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(raw)
}

func resolvePodName() string {
	if envHost := strings.TrimSpace(os.Getenv("HOSTNAME")); envHost != "" {
		return envHost
	}
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		return strings.TrimSpace(host)
	}
	return "customer-service-local"
}

func toTaskItem(row model.ScheduleTask) TaskItem {
	return TaskItem{
		TaskID:      row.TaskID,
		Cron:        row.Cron,
		Script:      row.Script,
		Status:      row.Status,
		Description: row.Description,
		NextRunAt:   row.NextRunAt,
		LastRunAt:   row.LastRunAt,
		UpdatedBy:   row.UpdatedBy,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}

func toLogItem(row model.ScheduleTaskLog) TaskLogItem {
	return TaskLogItem{
		ID:         row.ID,
		TaskID:     row.TaskID,
		Script:     row.Script,
		Pod:        row.Pod,
		Status:     row.Status,
		Result:     row.Result,
		ExecutedAt: row.ExecutedAt,
		FinishedAt: row.FinishedAt,
		ElapsedMs:  row.ElapsedMs,
	}
}
