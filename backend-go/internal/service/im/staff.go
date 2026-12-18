package im

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// StaffLoadCandidate 表示可参与自动排队分配的在线坐席负载快照。
type StaffLoadCandidate struct {
	StaffID     string
	DisplayName string
	ActiveCount int
	Capacity    int
	Priority    int
	SkillGroup  string
}

// StaffService 管理客服人员配置、坐席接单状态（AVAILABLE / AWAY）与实时在线负载概览。
type StaffService struct {
	db  *gorm.DB
	rdb *redis.Client

	mu           sync.RWMutex
	realtimePort port.RealtimePort
}

// NewStaffService 创建坐席配置与状态服务。
func NewStaffService(db *gorm.DB, rdb *redis.Client, realtimePort port.RealtimePort) *StaffService {
	return &StaffService{
		db:           db,
		rdb:          rdb,
		realtimePort: realtimePort,
	}
}

// SetRealtimePort 延迟注入实时网关端口。
func (s *StaffService) SetRealtimePort(rt port.RealtimePort) {
	s.mu.Lock()
	s.realtimePort = rt
	s.mu.Unlock()
}

func (s *StaffService) getRealtimePort() port.RealtimePort {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.realtimePort
}

// ListConfigs 查询全部后台账号及其客服分配配置（未初始化资料行时回退默认优先级与压力值）。
func (s *StaffService) ListConfigs(ctx context.Context) ([]StaffConfigDTO, error) {
	var users []model.AdminUser
	if err := s.db.WithContext(ctx).Order("id ASC").Find(&users).Error; err != nil {
		return nil, err
	}
	var profiles []model.IMStaffProfile
	_ = s.db.WithContext(ctx).Find(&profiles).Error
	profMap := make(map[string]model.IMStaffProfile, len(profiles))
	for _, p := range profiles {
		profMap[p.StaffID] = p
	}

	out := make([]StaffConfigDTO, 0, len(users))
	for _, u := range users {
		p, hasProf := profMap[u.UserID]
		out = append(out, toStaffConfigDTO(u, p, hasProf))
	}
	return out, nil
}

// SaveConfig 保存指定客服的昵称、优先级、压力值、技能组及启停状态。
func (s *StaffService) SaveConfig(ctx context.Context, staffID string, input StaffConfigSaveInput) (*StaffConfigDTO, error) {
	staffID = strings.TrimSpace(staffID)
	if !IsValidID(staffID) {
		return nil, errcode.IllegalParam("客服不存在")
	}

	var user model.AdminUser
	if err := s.db.WithContext(ctx).Where("user_id = ?", staffID).First(&user).Error; err != nil {
		return nil, errcode.IllegalParam("客服不存在")
	}

	name := strings.TrimSpace(input.Nickname)
	if name == "" || utf8.RuneCountInString(name) > 64 || input.Priority == nil || input.Capacity == nil || input.Enabled == nil {
		return nil, errcode.IllegalParam("客服配置不完整")
	}
	priority := *input.Priority
	capacity := *input.Capacity
	if priority < 0 || priority > 999 {
		return nil, errcode.IllegalParam("优先级要在 0 到 999 之间")
	}
	if capacity < 1 || capacity > 50 {
		return nil, errcode.IllegalParam("压力值要在 1 到 50 之间")
	}
	group := strings.TrimSpace(input.SkillGroup)
	if utf8.RuneCountInString(group) > 32 {
		return nil, errcode.IllegalParam("技能组不能超过 32 个字")
	}

	var statusVal int8
	if *input.Enabled {
		statusVal = 1
	}

	now := time.Now()
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.AdminUser{}).Where("user_id = ?", staffID).Updates(map[string]any{
			"nickname":    name,
			"status":      statusVal,
			"update_time": now,
		}).Error; err != nil {
			return err
		}

		prof := model.IMStaffProfile{
			StaffID:    staffID,
			Status:     StaffStatusAvailable,
			Capacity:   capacity,
			Priority:   priority,
			SkillGroup: group,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "staff_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"capacity", "priority", "skill_group", "updated_at"}),
		}).Create(&prof).Error
	})
	if err != nil {
		return nil, err
	}

	user.Nickname = name
	user.Status = statusVal
	savedProf := model.IMStaffProfile{
		StaffID:    staffID,
		Capacity:   capacity,
		Priority:   priority,
		SkillGroup: group,
	}
	dto := toStaffConfigDTO(user, savedProf, true)
	return &dto, nil
}

// GetStatus 查询坐席当前工作状态（无记录默认 AVAILABLE）。
func (s *StaffService) GetStatus(ctx context.Context, staffID string) (*StaffStatusDTO, error) {
	staffID = strings.TrimSpace(staffID)
	if !IsValidID(staffID) {
		return nil, errcode.IllegalParam("坐席不存在")
	}
	var prof model.IMStaffProfile
	status := StaffStatusAvailable
	if err := s.db.WithContext(ctx).Where("staff_id = ?", staffID).First(&prof).Error; err == nil {
		if parsed, ok := parseStaffStatus(prof.Status); ok {
			status = parsed
		}
	}
	return &StaffStatusDTO{
		StaffID: staffID,
		Status:  status,
	}, nil
}

// UpdateStatus 切换坐席自己的接单工作状态（AVAILABLE / AWAY / BUSY / OFFLINE）。
func (s *StaffService) UpdateStatus(ctx context.Context, staffID, rawStatus string) (*StaffStatusDTO, error) {
	staffID = strings.TrimSpace(staffID)
	if !IsValidID(staffID) {
		return nil, errcode.IllegalParam("坐席不存在")
	}
	parsed, ok := parseStaffStatus(rawStatus)
	if !ok {
		return nil, errcode.IllegalParam("不认识的状态")
	}

	now := time.Now()
	prof := model.IMStaffProfile{
		StaffID:   staffID,
		Status:    parsed,
		Capacity:  DefaultStaffCapacity,
		Priority:  DefaultStaffPriority,
		CreatedAt: now,
		UpdatedAt: now,
	}
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "staff_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"status", "updated_at"}),
	}).Create(&prof).Error
	if err != nil {
		return nil, err
	}
	return &StaffStatusDTO{
		StaffID: staffID,
		Status:  parsed,
	}, nil
}

// Overview 查询所有启用坐席的在线状态、当前接待数、容量及可分配标记。
func (s *StaffService) Overview(ctx context.Context) ([]StaffOverviewDTO, error) {
	rows, _, err := s.collectStaffSnapshot(ctx)
	return rows, err
}

// OnlineAssignableStaff 返回当前满足（启用 + 网关在线 + AVAILABLE + 未满载）的全部可分配坐席快照。
func (s *StaffService) OnlineAssignableStaff(ctx context.Context) ([]StaffLoadCandidate, error) {
	_, candidates, err := s.collectStaffSnapshot(ctx)
	return candidates, err
}

func (s *StaffService) collectStaffSnapshot(ctx context.Context) ([]StaffOverviewDTO, []StaffLoadCandidate, error) {
	var users []model.AdminUser
	if err := s.db.WithContext(ctx).Where("status = 1").Order("id ASC").Find(&users).Error; err != nil {
		return nil, nil, err
	}
	if len(users) == 0 {
		return []StaffOverviewDTO{}, nil, nil
	}

	var profiles []model.IMStaffProfile
	_ = s.db.WithContext(ctx).Find(&profiles).Error
	profMap := make(map[string]model.IMStaffProfile, len(profiles))
	for _, p := range profiles {
		profMap[p.StaffID] = p
	}

	type loadRow struct {
		StaffID     string `gorm:"column:staff_id"`
		ActiveCount int    `gorm:"column:active_count"`
	}
	var loadRows []loadRow
	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&model.IMSession{}).
		Select("assigned_staff_id AS staff_id, COUNT(*) AS active_count").
		Where("session_kind = ? AND status = ? AND expires_at > ? AND assigned_staff_id IS NOT NULL AND assigned_staff_id <> '' AND mode IN ?",
			KindHuman, StatusOpen, now, []string{ModeHumanAgent, ModeQueueing}).
		Group("assigned_staff_id").
		Scan(&loadRows).Error

	loads := make(map[string]int, len(loadRows))
	for _, lr := range loadRows {
		loads[lr.StaffID] = lr.ActiveCount
	}

	overviews := make([]StaffOverviewDTO, 0, len(users))
	var candidates []StaffLoadCandidate

	for _, u := range users {
		prof, hasProf := profMap[u.UserID]
		status := StaffStatusAvailable
		if hasProf {
			if parsed, ok := parseStaffStatus(prof.Status); ok {
				status = parsed
			}
		}
		capVal := DefaultStaffCapacity
		if hasProf && prof.Capacity > 0 {
			capVal = prof.Capacity
		}
		prioVal := DefaultStaffPriority
		if hasProf {
			prioVal = prof.Priority
		}
		skillGroup := ""
		if hasProf {
			skillGroup = strings.TrimSpace(prof.SkillGroup)
		}

		displayName := strings.TrimSpace(u.Nickname)
		if displayName == "" {
			displayName = u.Email
		}

		isOnline := s.isStaffOnline(ctx, u.UserID)
		active := loads[u.UserID]
		assignable := isOnline && status == StaffStatusAvailable && active < capVal

		overviews = append(overviews, StaffOverviewDTO{
			StaffID:     u.UserID,
			Nickname:    displayName,
			Email:       u.Email,
			Status:      status,
			Online:      isOnline,
			ActiveCount: active,
			Capacity:    capVal,
			Assignable:  assignable,
		})

		if assignable {
			candidates = append(candidates, StaffLoadCandidate{
				StaffID:     u.UserID,
				DisplayName: displayName,
				ActiveCount: active,
				Capacity:    capVal,
				Priority:    prioVal,
				SkillGroup:  skillGroup,
			})
		}
	}
	return overviews, candidates, nil
}

func (s *StaffService) isStaffOnline(ctx context.Context, staffID string) bool {
	if rt := s.getRealtimePort(); rt != nil {
		return rt.IsStaffOnline(ctx, staffID)
	}
	if s.rdb == nil {
		return false
	}
	actKey := "im:route:actor:STAFF:" + staffID
	sids, err := s.rdb.SMembers(ctx, actKey).Result()
	if err != nil || len(sids) == 0 {
		return false
	}
	for _, sid := range sids {
		raw, err := s.rdb.Get(ctx, "im:route:session:"+sid).Result()
		if err == nil && raw != "" {
			var rec struct {
				ActorType string `json:"actor_type"`
				ActorID   string `json:"actor_id"`
			}
			if json.Unmarshal([]byte(raw), &rec) == nil && rec.ActorType == port.ActorStaff && rec.ActorID == staffID {
				return true
			}
		}
		_ = s.rdb.SRem(ctx, actKey, sid).Err()
	}
	return false
}

func parseStaffStatus(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case StaffStatusAvailable:
		return StaffStatusAvailable, true
	case StaffStatusAway:
		return StaffStatusAway, true
	case StaffStatusBusy:
		return StaffStatusBusy, true
	case StaffStatusOffline:
		return StaffStatusOffline, true
	default:
		return "", false
	}
}

func toStaffConfigDTO(u model.AdminUser, prof model.IMStaffProfile, hasProf bool) StaffConfigDTO {
	name := strings.TrimSpace(u.Nickname)
	if name == "" {
		name = u.Email
	}
	prio := DefaultStaffPriority
	capVal := DefaultStaffCapacity
	group := ""
	if hasProf {
		prio = prof.Priority
		if prof.Capacity > 0 {
			capVal = prof.Capacity
		}
		group = prof.SkillGroup
	}
	return StaffConfigDTO{
		StaffID:    u.UserID,
		Nickname:   name,
		Email:      u.Email,
		Priority:   prio,
		Capacity:   capVal,
		SkillGroup: group,
		Enabled:    u.Status == 1,
	}
}
