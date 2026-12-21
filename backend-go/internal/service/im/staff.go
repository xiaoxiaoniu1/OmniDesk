package im

import (
	"context"
	"encoding/json"
	"errors"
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

func displayName(u model.AdminUser) string {
	if name := strings.TrimSpace(u.Nickname); name != "" {
		return name
	}
	return u.Email
}

func staffName(db *gorm.DB, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	var u model.AdminUser
	err := db.Select("nickname,email").Where("user_id = ?", id).Take(&u).Error
	return displayName(u), missingAs(err, nil)
}

type staffRow struct {
	model.AdminUser
	Capacity, Priority     int
	SkillGroup, WorkStatus string
}

func staffDirectory(db *gorm.DB) ([]staffRow, error) {
	var rows []staffRow
	err := db.Table("admin_user AS u").
		Select(`u.user_id, u.nickname, u.email, u.status, p.skill_group, p.status AS work_status,
			COALESCE(p.priority,?) AS priority, CASE WHEN p.capacity > 0 THEN p.capacity ELSE ? END AS capacity`, DefaultStaffPriority, DefaultStaffCapacity).
		Joins("LEFT JOIN im_staff_profile p ON p.staff_id = u.user_id").Order("u.id").Find(&rows).Error
	return rows, err
}

func (r staffRow) config() StaffConfigDTO {
	return StaffConfigDTO{StaffID: r.UserID, Nickname: displayName(r.AdminUser), Email: r.Email,
		Priority: r.Priority, Capacity: r.Capacity, SkillGroup: r.SkillGroup, Enabled: r.Status == 1}
}

// ListConfigs 查询后台账号及其客服分配配置。
func (s *StaffService) ListConfigs(ctx context.Context) ([]StaffConfigDTO, error) {
	rows, err := staffDirectory(s.db.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]StaffConfigDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.config())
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
		if err := LockForUpdate(tx).Where("user_id = ?", staffID).Take(&user).Error; err != nil {
			return missingAs(err, errcode.IllegalParam("客服不存在"))
		}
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
	dto := staffRow{AdminUser: user, Capacity: capacity, Priority: priority, SkillGroup: group}.config()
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
	err := s.db.WithContext(ctx).Where("staff_id = ?", staffID).Take(&prof).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if parsed, ok := parseStaffStatus(prof.Status); ok {
		status = parsed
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

func activeStaffSessions(db *gorm.DB, now time.Time) *gorm.DB {
	return db.Model(&model.IMSession{}).
		Where("session_kind = ? AND status = ? AND expires_at > ? AND mode IN ?",
			KindHuman, StatusOpen, now, []string{ModeHumanAgent, ModeQueueing})
}

func (s *StaffService) collectStaffSnapshot(ctx context.Context) ([]StaffOverviewDTO, []StaffLoadCandidate, error) {
	db := s.db.WithContext(ctx)
	users, err := staffDirectory(db.Where("u.status = 1"))
	if err != nil {
		return nil, nil, err
	}
	if len(users) == 0 {
		return []StaffOverviewDTO{}, nil, nil
	}
	var counts []struct {
		StaffID     string
		ActiveCount int
	}
	err = activeStaffSessions(db, time.Now()).Where("assigned_staff_id IS NOT NULL").
		Select("assigned_staff_id AS staff_id, COUNT(*) AS active_count").Group("assigned_staff_id").Scan(&counts).Error
	if err != nil {
		return nil, nil, err
	}
	loads := make(map[string]int, len(counts))
	for _, row := range counts {
		loads[row.StaffID] = row.ActiveCount
	}
	overviews := make([]StaffOverviewDTO, 0, len(users))
	var candidates []StaffLoadCandidate
	rt := s.getRealtimePort()
	for _, u := range users {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		status, ok := parseStaffStatus(u.WorkStatus)
		if !ok {
			status = StaffStatusAvailable
		}
		name := displayName(u.AdminUser)
		online := s.isStaffOnline(ctx, rt, u.UserID)
		count := loads[u.UserID]
		assignable := online && status == StaffStatusAvailable && count < u.Capacity
		overviews = append(overviews, StaffOverviewDTO{
			StaffID: u.UserID, Nickname: name, Email: u.Email, Status: status, Online: online,
			ActiveCount: count, Capacity: u.Capacity, Assignable: assignable,
		})
		if assignable {
			candidates = append(candidates, StaffLoadCandidate{
				StaffID: u.UserID, DisplayName: name, ActiveCount: count, Capacity: u.Capacity,
				Priority: u.Priority, SkillGroup: strings.TrimSpace(u.SkillGroup),
			})
		}
	}
	return overviews, candidates, nil
}

func (s *StaffService) isStaffOnline(ctx context.Context, rt port.RealtimePort, staffID string) bool {
	if rt != nil {
		return rt.IsStaffOnline(ctx, staffID)
	}
	if s.rdb == nil {
		return false
	}
	ids, err := s.rdb.SMembers(ctx, "im:route:actor:STAFF:"+staffID).Result()
	if err != nil || len(ids) == 0 {
		return false
	}
	for i := range ids {
		ids[i] = "im:route:session:" + ids[i]
	}
	routes, err := s.rdb.MGet(ctx, ids...).Result()
	if err != nil {
		return false
	}
	for _, v := range routes {
		raw, ok := v.(string)
		if !ok {
			continue
		}
		var route struct {
			ActorType string `json:"actor_type"`
			ActorID   string `json:"actor_id"`
		}
		if json.Unmarshal([]byte(raw), &route) == nil && route.ActorType == port.ActorStaff && route.ActorID == staffID {
			return true
		}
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
