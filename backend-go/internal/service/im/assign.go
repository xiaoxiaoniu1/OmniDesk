package im

import (
	"cmp"
	"context"
	"errors"
	"math/rand/v2"
	"slices"

	"strings"
	"sync"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"gorm.io/gorm"
)

// AssignWorker 负责人工排队队列的 1s 自动分配（按技能组最高优先级 + 组内优先级与剩余容量饱和度排序）及超时安抚提示。
type AssignWorker struct {
	cfg        *config.Config
	db         *gorm.DB
	staffSvc   *StaffService
	handoffSvc *HandoffService

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	done        chan struct{}
}

// NewAssignWorker 创建自动分配后台工作者。任务由接管事务直接写入。
func NewAssignWorker(cfg *config.Config, db *gorm.DB, staffSvc *StaffService, handoffSvc *HandoffService) *AssignWorker {
	return &AssignWorker{cfg: cfg, db: db, staffSvc: staffSvc, handoffSvc: handoffSvc}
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

// Start 每轮启动独立的退出信号，避免 Stop 等待下一轮的协程。
func (w *AssignWorker) Start(parent context.Context) {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()
	if w.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	w.cancel, w.done = cancel, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		prep := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		defer prep.Stop()
		w.PrepareRound(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-prep.C:
				w.PrepareRound(ctx)
			case <-ticker.C:
				_, err := w.DistributeOnce(ctx)
				reportFailure("distribute IM session", err)
			}
		}
	}()
}

// Stop 取消并等待当前分配协程，可与其他启停操作并发执行。
func (w *AssignWorker) Stop() {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()
	if w.cancel != nil {
		w.cancel()
		<-w.done
		w.cancel, w.done = nil, nil
	}
}

// DistributeOnce 按排队时间尝试接入，单轮至多分配一个小会话。
func (w *AssignWorker) DistributeOnce(ctx context.Context) (bool, error) {
	if !assignmentEnabled(w.cfg) || w.db == nil || w.staffSvc == nil || w.handoffSvc == nil {
		return false, nil
	}
	var pending []model.IMAssignTask
	err := w.db.WithContext(ctx).Where("status = ? AND (lease_until IS NULL OR lease_until <= ?)", taskPending, time.Now()).
		Order("queued_at, id").Limit(w.sweepBatch()).Find(&pending).Error
	if err != nil || len(pending) == 0 {
		return false, err
	}
	candidates, err := w.staffSvc.OnlineAssignableStaff(ctx)
	if err != nil || len(candidates) == 0 {
		return false, err
	}
	ordered := make([]StaffLoadCandidate, 0, len(candidates))
	for _, group := range OrderSkillGroups(candidates) {
		sortGroupCandidates(group)
		ordered = append(ordered, group...)
	}
	for _, task := range pending {
		if !IsValidID(task.TaskID) {
			continue
		}
		assigned, err := w.tryAssignOne(ctx, task, ordered)
		if err != nil || assigned {
			return assigned, err
		}
	}
	return false, nil
}

func (w *AssignWorker) tryAssignOne(ctx context.Context, task model.IMAssignTask, candidates []StaffLoadCandidate) (bool, error) {
	now := time.Now()
	// 每次尝试独占一个租约标识，同一实例并发巡检也不能相互释放租约。
	owner := ids.NewID()
	db := w.db.WithContext(ctx)
	res := db.Model(&model.IMAssignTask{}).
		Where("task_id = ? AND status = ? AND queued_at = ?", task.TaskID, taskPending, task.QueuedAt).
		Where("(lease_until IS NULL OR lease_until <= ?)", now).
		Updates(map[string]any{"lease_owner": owner, "lease_until": now.Add(w.leaseDuration())})
	if res.Error != nil || res.RowsAffected == 0 {
		return false, res.Error
	}

	var claimErr error
	for _, cand := range candidates {
		assigned, err := w.claimLeased(ctx, task, owner, cand)
		if errors.Is(err, errCandidateUnavailable) {
			continue
		}
		if err == nil {
			return assigned, nil
		}
		claimErr = err
		break
	}
	err := releaseLease(db, task.TaskID, owner)
	return false, errors.Join(claimErr, err)
}

func releaseLease(db *gorm.DB, taskID, owner string) error {
	return db.Model(&model.IMAssignTask{}).Where("task_id = ? AND status = ? AND lease_owner = ?", taskID, taskPending, owner).
		Updates(map[string]any{"lease_owner": nil, "lease_until": nil, "attempts": gorm.Expr("attempts + 1"), "next_run_at": time.Now()}).Error
}

func (w *AssignWorker) claimLeased(ctx context.Context, task model.IMAssignTask, owner string, cand StaffLoadCandidate) (bool, error) {
	h := w.handoffSvc
	assigned := false
	err := h.chat.transact(ctx, task.ConversationID, func(t *conversationTx) error {
		var leased model.IMAssignTask
		err := LockForUpdate(t.db).Where("task_id = ? AND session_id = ? AND status = ? AND lease_owner = ? AND lease_until > ?",
			task.TaskID, task.SessionID, taskPending, owner, time.Now()).Take(&leased).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if t.human == nil || t.human.SessionID != leased.SessionID {
			return cancelPending(t.db, []string{leased.SessionID}, t.now)
		}
		if !isUnassignedQueue(t.human) {
			if staffIDOf(t.human) != "" {
				return markAssigned(t.db, t.human, t.now)
			}
			return cancelPending(t.db, []string{leased.SessionID}, t.now)
		}
		if err := h.assignStaff(t, cand.StaffID, NoticeClaimed(cand.DisplayName), true); err != nil {
			return err
		}
		assigned = true
		return nil
	})
	return assigned && err == nil, err
}

// OrderSkillGroups 按组内最高技能优先级降序排列各技能组候选坐席。
func OrderSkillGroups(candidates []StaffLoadCandidate) [][]StaffLoadCandidate {
	grouped := make(map[string][]StaffLoadCandidate)
	priority := make(map[string]int)
	keys := make([]string, 0)
	for _, candidate := range candidates {
		key := strings.TrimSpace(candidate.SkillGroup)
		if _, exists := grouped[key]; !exists {
			keys = append(keys, key)
		}
		grouped[key] = append(grouped[key], candidate)
		priority[key] = max(priority[key], candidate.Priority)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(priority[b], priority[a]), strings.Compare(a, b))
	})
	groups := make([][]StaffLoadCandidate, 0, len(keys))
	for _, key := range keys {
		groups = append(groups, grouped[key])
	}
	return groups
}

// 组内先按优先级降序，再按负载比例升序；同级同负载随机打散。
func sortGroupCandidates(group []StaffLoadCandidate) {
	rand.Shuffle(len(group), func(i, j int) { group[i], group[j] = group[j], group[i] })
	slices.SortStableFunc(group, func(a, b StaffLoadCandidate) int {
		if a.Priority != b.Priority {
			return cmp.Compare(b.Priority, a.Priority)
		}
		return cmp.Compare(int64(a.ActiveCount)*int64(max(1, b.Capacity)), int64(b.ActiveCount)*int64(max(1, a.Capacity)))
	})
}
