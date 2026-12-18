package im

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AssignWorker 负责人工排队队列的 1s 自动分配（按技能组最高优先级 + 组内优先级与剩余容量饱和度排序）及超时安抚提示。
type AssignWorker struct {
	cfg        *config.Config
	db         *gorm.DB
	staffSvc   *StaffService
	handoffSvc *HandoffService
	instanceID string

	rngMu sync.Mutex
	rng   *rand.Rand

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	wg          sync.WaitGroup
}

// NewAssignWorker 创建自动分配后台工作者，并自动向 HandoffService 注册入队钩子。
func NewAssignWorker(cfg *config.Config, db *gorm.DB, staffSvc *StaffService, handoffSvc *HandoffService) *AssignWorker {
	host, _ := os.Hostname()
	if strings.TrimSpace(host) == "" {
		host = ids.NewID()[:8]
	}
	w := &AssignWorker{
		cfg:        cfg,
		db:         db,
		staffSvc:   staffSvc,
		handoffSvc: handoffSvc,
		instanceID: host,
		rng:        rand.New(rand.NewSource(time.Now().UnixNano())),
	}
	if handoffSvc != nil {
		handoffSvc.SetEnqueueFunc(w.Enqueue)
	}
	return w
}

func (w *AssignWorker) assignEnabled() bool {
	if w.cfg == nil {
		return true
	}
	// config.yaml 默认 true；零值 Config 在单测中若显式构造 AssignWorker 也允许运行
	if w.cfg.IM.Assign.LeaseSeconds == 0 && w.cfg.IM.Assign.SweepBatch == 0 && !w.cfg.IM.Assign.Enabled {
		return true
	}
	return w.cfg.IM.Assign.Enabled
}

func (w *AssignWorker) sweepBatch() int {
	if w.cfg != nil && w.cfg.IM.Assign.SweepBatch > 0 {
		return w.cfg.IM.Assign.SweepBatch
	}
	return 50
}

func (w *AssignWorker) leaseDuration() time.Duration {
	sec := 15
	if w.cfg != nil && w.cfg.IM.Assign.LeaseSeconds > 0 {
		sec = w.cfg.IM.Assign.LeaseSeconds
	}
	return time.Duration(sec) * time.Second
}

func (w *AssignWorker) maxWaitDuration() time.Duration {
	mins := 5
	if w.cfg != nil && w.cfg.IM.Assign.MaxWaitMinutes > 0 {
		mins = w.cfg.IM.Assign.MaxWaitMinutes
	}
	return time.Duration(mins) * time.Minute
}

// Start 启动每秒巡检与自动分配协程。
func (w *AssignWorker) Start(parent context.Context) {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()
	if w.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	w.cancel = cancel
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(1 * time.Second)
		prepTicker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		defer prepTicker.Stop()

		w.PrepareRound(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-prepTicker.C:
				w.PrepareRound(ctx)
			case <-ticker.C:
				_, _ = w.DistributeOnce(ctx)
			}
		}
	}()
}

// Stop 优雅停止自动分配后台协程。
func (w *AssignWorker) Stop() {
	w.lifecycleMu.Lock()
	cancel := w.cancel
	w.cancel = nil
	w.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
		w.wg.Wait()
	}
}

// Enqueue 登记或重置一条人工小会话的排队分配任务。
func (w *AssignWorker) Enqueue(ctx context.Context, conversationID, sessionID string) {
	if !w.assignEnabled() {
		return
	}
	enqueueAssignTaskDB(ctx, w.cfg, w.db, conversationID, sessionID)
}

func enqueueAssignTaskDB(ctx context.Context, _ *config.Config, db *gorm.DB, conversationID, sessionID string) {
	if db == nil || !IsValidID(conversationID) || !IsValidID(sessionID) {
		return
	}
	now := time.Now()
	var existing model.IMAssignTask
	if err := db.WithContext(ctx).Where("session_id = ?", sessionID).First(&existing).Error; err == nil {
		if existing.Status != "PENDING" {
			_ = db.WithContext(ctx).Model(&model.IMAssignTask{}).
				Where("task_id = ? AND status <> ?", existing.TaskID, "PENDING").
				Updates(map[string]any{
					"status":      "PENDING",
					"attempts":    0,
					"next_run_at": now,
					"queued_at":   now,
					"lease_until": nil,
					"lease_owner": nil,
					"staff_id":    nil,
					"notified":    0,
					"updated_at":  now,
				}).Error
		}
		return
	}

	task := model.IMAssignTask{
		TaskID:         ids.NewID(),
		ConversationID: conversationID,
		SessionID:      sessionID,
		Status:         "PENDING",
		Attempts:       0,
		NextRunAt:      now,
		QueuedAt:       now,
		Notified:       0,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	_ = db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&task).Error
}

// PrepareRound 补登记遗漏的排队会话，并向排队超时的客户发送一次系统繁忙提醒。
func (w *AssignWorker) PrepareRound(ctx context.Context) {
	if !w.assignEnabled() || w.db == nil {
		return
	}
	now := time.Now()
	batch := w.sweepBatch()

	// 1. 补登记没有 im_assign_task 的 QUEUEING 人工小会话
	var openQueued []model.IMSession
	_ = w.db.WithContext(ctx).
		Where("session_kind = ? AND status = ? AND mode = ? AND (assigned_staff_id IS NULL OR assigned_staff_id = '') AND expires_at > ?",
			KindHuman, StatusOpen, ModeQueueing, now).
		Order("id ASC").
		Limit(batch).
		Find(&openQueued).Error

	for _, sess := range openQueued {
		var cnt int64
		_ = w.db.WithContext(ctx).Model(&model.IMAssignTask{}).Where("session_id = ?", sess.SessionID).Count(&cnt).Error
		if cnt == 0 {
			w.Enqueue(ctx, sess.ConversationID, sess.SessionID)
		}
	}

	// 2. 向排队等待超过阈值的客户发送一次系统提醒
	if w.handoffSvc == nil {
		return
	}
	deadline := now.Add(-w.maxWaitDuration())
	var overdue []model.IMAssignTask
	_ = w.db.WithContext(ctx).
		Where("status = ? AND notified = 0 AND queued_at <= ?", "PENDING", deadline).
		Order("queued_at ASC, id ASC").
		Limit(batch).
		Find(&overdue).Error

	for _, task := range overdue {
		if _, err := w.handoffSvc.NotifyQueued(ctx, task.ConversationID, NoticeBusy); err == nil {
			_ = w.db.WithContext(ctx).Model(&model.IMAssignTask{}).
				Where("task_id = ? AND notified = 0", task.TaskID).
				Updates(map[string]any{
					"notified":   1,
					"updated_at": time.Now(),
				}).Error
		}
	}
}

// DistributeOnce 执行一轮先来先服务排队分配，成功接入一条会话后返回 true。
func (w *AssignWorker) DistributeOnce(ctx context.Context) (bool, error) {
	if !w.assignEnabled() || w.db == nil || w.staffSvc == nil || w.handoffSvc == nil {
		return false, nil
	}
	now := time.Now()
	var pending []model.IMAssignTask
	if err := w.db.WithContext(ctx).
		Where("status = ? AND (lease_until IS NULL OR lease_until < ?)", "PENDING", now).
		Order("queued_at ASC, id ASC").
		Limit(w.sweepBatch()).
		Find(&pending).Error; err != nil || len(pending) == 0 {
		return false, err
	}

	candidates, err := w.staffSvc.OnlineAssignableStaff(ctx)
	if err != nil || len(candidates) == 0 {
		return false, err
	}

	groups := OrderSkillGroups(candidates)
	for _, task := range pending {
		if !IsValidID(task.TaskID) {
			continue
		}
		if w.tryAssignOne(ctx, task, groups) {
			return true, nil
		}
	}
	return false, nil
}

func (w *AssignWorker) tryAssignOne(ctx context.Context, task model.IMAssignTask, groups [][]StaffLoadCandidate) bool {
	now := time.Now()
	leaseUntil := now.Add(w.leaseDuration())
	res := w.db.WithContext(ctx).Model(&model.IMAssignTask{}).
		Where("task_id = ? AND status = ? AND (lease_until IS NULL OR lease_until < ?)", task.TaskID, "PENDING", now).
		Updates(map[string]any{
			"lease_until": leaseUntil,
			"lease_owner": w.instanceID,
			"updated_at":  now,
		})
	if res.Error != nil || res.RowsAffected == 0 {
		return false
	}

	settled := false
	defer func() {
		if !settled {
			_ = w.db.WithContext(ctx).Model(&model.IMAssignTask{}).
				Where("task_id = ? AND status = ?", task.TaskID, "PENDING").
				Updates(map[string]any{
					"attempts":    gorm.Expr("attempts + 1"),
					"next_run_at": time.Now(),
					"lease_until": nil,
					"lease_owner": nil,
					"updated_at":  time.Now(),
				}).Error
		}
	}()

	var sess model.IMSession
	if err := w.db.WithContext(ctx).Where("session_id = ?", task.SessionID).First(&sess).Error; err != nil {
		w.finishTask(ctx, task.TaskID, nil)
		settled = true
		return false
	}
	if !isUnassignedQueue(&sess) {
		w.finishTask(ctx, task.TaskID, &sess)
		settled = true
		return false
	}

	for _, group := range groups {
		ordered := w.sortGroupCandidates(group)
		for _, cand := range ordered {
			maxCap := cand.Capacity
			if maxCap < 1 {
				maxCap = 1
			}
			if cand.ActiveCount >= maxCap {
				continue
			}
			if _, err := w.handoffSvc.ClaimWithDisplayName(ctx, cand.StaffID, task.ConversationID, cand.DisplayName); err == nil {
				_ = w.db.WithContext(ctx).Model(&model.IMAssignTask{}).
					Where("task_id = ? AND status <> ?", task.TaskID, "CANCELLED").
					Updates(map[string]any{
						"status":      "ASSIGNED",
						"staff_id":    cand.StaffID,
						"lease_until": nil,
						"lease_owner": nil,
						"updated_at":  time.Now(),
					}).Error
				settled = true
				logger.L().Info("im queue auto-assigned to staff",
					zap.String("conversationId", task.ConversationID),
					zap.String("sessionId", task.SessionID),
					zap.String("staffId", cand.StaffID),
				)
				return true
			}

			var after model.IMSession
			if err := w.db.WithContext(ctx).Where("session_id = ?", task.SessionID).First(&after).Error; err != nil || !isUnassignedQueue(&after) {
				if err == nil {
					w.finishTask(ctx, task.TaskID, &after)
				} else {
					w.finishTask(ctx, task.TaskID, nil)
				}
				settled = true
				return false
			}
		}
	}
	return false
}

func (w *AssignWorker) finishTask(ctx context.Context, taskID string, sess *model.IMSession) {
	now := time.Now()
	if sess != nil && sess.AssignedStaffID != nil && *sess.AssignedStaffID != "" &&
		sess.Status == StatusOpen && (sess.Mode == ModeQueueing || sess.Mode == ModeHumanAgent) {
		_ = w.db.WithContext(ctx).Model(&model.IMAssignTask{}).
			Where("task_id = ? AND status <> ?", taskID, "CANCELLED").
			Updates(map[string]any{
				"status":      "ASSIGNED",
				"staff_id":    *sess.AssignedStaffID,
				"lease_until": nil,
				"lease_owner": nil,
				"updated_at":  now,
			}).Error
		return
	}
	_ = w.db.WithContext(ctx).Model(&model.IMAssignTask{}).
		Where("task_id = ? AND status <> ?", taskID, "ASSIGNED").
		Updates(map[string]any{
			"status":      "CANCELLED",
			"lease_until": nil,
			"lease_owner": nil,
			"updated_at":  now,
		}).Error
}

func isUnassignedQueue(sess *model.IMSession) bool {
	if sess == nil {
		return false
	}
	return sess.Status == StatusOpen &&
		sess.Mode == ModeQueueing &&
		(sess.AssignedStaffID == nil || strings.TrimSpace(*sess.AssignedStaffID) == "")
}

// OrderSkillGroups 按组内最高技能优先级降序排列各技能组候选坐席。
func OrderSkillGroups(candidates []StaffLoadCandidate) [][]StaffLoadCandidate {
	grouped := make(map[string][]StaffLoadCandidate)
	var keys []string
	for _, c := range candidates {
		g := strings.TrimSpace(c.SkillGroup)
		if _, exists := grouped[g]; !exists {
			keys = append(keys, g)
		}
		grouped[g] = append(grouped[g], c)
	}
	groups := make([][]StaffLoadCandidate, 0, len(keys))
	for _, k := range keys {
		groups = append(groups, grouped[k])
	}
	sort.SliceStable(groups, func(i, j int) bool {
		si := maxGroupPriority(groups[i])
		sj := maxGroupPriority(groups[j])
		if si != sj {
			return si > sj
		}
		gi := strings.TrimSpace(groups[i][0].SkillGroup)
		gj := strings.TrimSpace(groups[j][0].SkillGroup)
		return gi < gj
	})
	return groups
}

func (w *AssignWorker) sortGroupCandidates(group []StaffLoadCandidate) []StaffLoadCandidate {
	cp := make([]StaffLoadCandidate, len(group))
	copy(cp, group)
	if len(cp) > 1 {
		w.rngMu.Lock()
		w.rng.Shuffle(len(cp), func(i, j int) { cp[i], cp[j] = cp[j], cp[i] })
		w.rngMu.Unlock()
	}
	sort.SliceStable(cp, func(i, j int) bool {
		if cp[i].Priority != cp[j].Priority {
			return cp[i].Priority > cp[j].Priority
		}
		capI := cp[i].Capacity
		if capI < 1 {
			capI = 1
		}
		capJ := cp[j].Capacity
		if capJ < 1 {
			capJ = 1
		}
		// 交叉相乘比较饱和度 active/capacity，越小剩余比例越大
		return int64(cp[i].ActiveCount)*int64(capJ) < int64(cp[j].ActiveCount)*int64(capI)
	})
	return cp
}

func maxGroupPriority(group []StaffLoadCandidate) int {
	best := 0
	for _, item := range group {
		if item.Priority > best {
			best = item.Priority
		}
	}
	return best
}

// MaintenanceHandlers 导出可注册到动态定时任务调度器的内置 IM 维护脚本切片。
func MaintenanceHandlers(cfg *config.Config, db *gorm.DB, attSvc *AttachmentService, assignWorker *AssignWorker) []port.ScheduleHandler {
	handlers := []port.ScheduleHandler{
		&sessionOutboxMaintenanceHandler{cfg: cfg, db: db},
	}
	if attSvc != nil {
		handlers = append(handlers, &attachmentCleanupHandler{attSvc: attSvc})
	}
	if assignWorker != nil {
		handlers = append(handlers, &assignSweepHandler{worker: assignWorker})
	}
	return handlers
}

type sessionOutboxMaintenanceHandler struct {
	cfg *config.Config
	db  *gorm.DB
}

func (h *sessionOutboxMaintenanceHandler) ScriptCode() string  { return "im_session_maintenance" }
func (h *sessionOutboxMaintenanceHandler) DisplayName() string { return "IM 到期会话与 Outbox 清理" }
func (h *sessionOutboxMaintenanceHandler) DefaultCron() string { return "*/30 * * * * *" }
func (h *sessionOutboxMaintenanceHandler) DefaultDescription() string {
	return "结束到期小会话并分批清理已完成的 Outbox 事件"
}

func (h *sessionOutboxMaintenanceHandler) Execute(ctx context.Context) (string, error) {
	if h.db == nil {
		return "skipped: nil db", nil
	}
	now := time.Now()
	expRes := h.db.WithContext(ctx).Model(&model.IMSession{}).
		Where("status = ? AND expires_at <= ?", StatusOpen, now).
		Updates(map[string]any{
			"status":                StatusEnded,
			"mode":                  ModeClosed,
			"current_generation_id": nil,
			"ended_at":              now,
			"updated_at":            now,
		})
	if expRes.Error != nil {
		return "", expRes.Error
	}

	retentionHours := 24
	if h.cfg != nil && h.cfg.IM.OutboxRetentionHours > 0 {
		retentionHours = h.cfg.IM.OutboxRetentionHours
	}
	cutoff := now.Add(-time.Duration(retentionHours) * time.Hour)

	var doneIDs []int64
	if err := h.db.WithContext(ctx).Model(&model.IMOutbox{}).
		Where("status = ? AND updated_at < ?", "DONE", cutoff).
		Order("id ASC").
		Limit(500).
		Pluck("id", &doneIDs).Error; err != nil {
		return "", err
	}
	var purged int64
	if len(doneIDs) > 0 {
		delRes := h.db.WithContext(ctx).Where("id IN ?", doneIDs).Delete(&model.IMOutbox{})
		if delRes.Error != nil {
			return "", delRes.Error
		}
		purged = delRes.RowsAffected
	}
	return fmt.Sprintf("expired_sessions=%d purged_outbox=%d", expRes.RowsAffected, purged), nil
}

type attachmentCleanupHandler struct {
	attSvc *AttachmentService
}

func (h *attachmentCleanupHandler) ScriptCode() string  { return "im_attachment_cleanup" }
func (h *attachmentCleanupHandler) DisplayName() string { return "未发送过期媒体附件回收" }
func (h *attachmentCleanupHandler) DefaultCron() string { return "0 * * * *" }
func (h *attachmentCleanupHandler) DefaultDescription() string {
	return "定期回收未发送的过期图片和视频附件"
}

func (h *attachmentCleanupHandler) Execute(ctx context.Context) (string, error) {
	removed, err := h.attSvc.CleanupExpired(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed_attachments=%d", removed), nil
}

type assignSweepHandler struct {
	worker *AssignWorker
}

func (h *assignSweepHandler) ScriptCode() string         { return "im_staff_assign_sweep" }
func (h *assignSweepHandler) DisplayName() string        { return "人工排队会话分配巡检" }
func (h *assignSweepHandler) DefaultCron() string        { return "* * * * *" }
func (h *assignSweepHandler) DefaultDescription() string { return "转人工排队会话自动分配巡检" }

func (h *assignSweepHandler) Execute(ctx context.Context) (string, error) {
	h.worker.PrepareRound(ctx)
	assigned, err := h.worker.DistributeOnce(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("assigned=%v", assigned), nil
}
