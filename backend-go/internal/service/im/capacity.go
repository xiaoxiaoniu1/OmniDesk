package im

import (
	"errors"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm/clause"
)

var errCandidateUnavailable = errors.New("IM staff no longer assignable")

// 接入和转交都在目标坐席的资料行上串行校验容量。COUNT 使用最新提交的数据，
// 无需锁住该坐席正在服务的其他会话，避免两个坐席互转时反向等待。
func reserveCapacity(t *conversationTx, staffID string, automatic bool) error {
	if automatic || t.human.Mode == ModeHumanAgent {
		var user model.AdminUser
		err := LockForUpdate(t.db).Select("status").Where("user_id = ? AND status = 1", staffID).Take(&user).Error
		if err != nil {
			if automatic {
				return missingAs(err, errCandidateUnavailable)
			}
			return missingAs(err, errcode.IllegalParam("坐席不存在"))
		}
	}
	defaults := model.IMStaffProfile{StaffID: staffID, Status: StaffStatusAvailable, Capacity: DefaultStaffCapacity, Priority: DefaultStaffPriority}
	if err := t.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&defaults).Error; err != nil {
		return err
	}
	var profile model.IMStaffProfile
	if err := LockForUpdate(t.db).Where("staff_id = ?", staffID).Take(&profile).Error; err != nil {
		return err
	}
	if automatic {
		if status, ok := parseStaffStatus(profile.Status); ok && status != StaffStatusAvailable {
			return errCandidateUnavailable
		}
	}
	capacity := profile.Capacity
	if capacity <= 0 {
		capacity = DefaultStaffCapacity
	}
	now := time.Now()
	var count int64
	err := activeStaffSessions(t.db, now).
		Where("assigned_staff_id = ? AND session_id <> ?", staffID, t.human.SessionID).Count(&count).Error
	if err != nil {
		return err
	}
	if count >= int64(capacity) {
		if automatic {
			return errCandidateUnavailable
		}
		return errcode.IllegalParam("接待已满")
	}
	return t.db.Model(&profile).Update("last_assigned_at", now).Error
}
