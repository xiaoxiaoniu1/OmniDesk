package im

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// HandoffService 处理客户转人工、坐席接入（claim）、转交（transfer）、结束会话（close）与排队提醒（实现 port.IMHandoffPort）。
type HandoffService struct {
	cfg  *config.Config
	db   *gorm.DB
	chat *ChatService

	mu        sync.RWMutex
	enqueueFn func(ctx context.Context, conversationID, sessionID string)
}

var _ port.IMHandoffPort = (*HandoffService)(nil)

// NewHandoffService 创建转人工与坐席接待流转服务。
func NewHandoffService(cfg *config.Config, db *gorm.DB, chat *ChatService) *HandoffService {
	return &HandoffService{
		cfg:  cfg,
		db:   db,
		chat: chat,
	}
}

// SetEnqueueFunc 绑定排队分配入队回调（由 AssignWorker 注册）。
func (h *HandoffService) SetEnqueueFunc(fn func(ctx context.Context, conversationID, sessionID string)) {
	h.mu.Lock()
	h.enqueueFn = fn
	h.mu.Unlock()
}

func (h *HandoffService) enqueueIfAssignable(ctx context.Context, conversationID, sessionID, mode string, assignedStaffID *string) {
	if mode != ModeQueueing || (assignedStaffID != nil && *assignedStaffID != "") {
		return
	}
	h.mu.RLock()
	fn := h.enqueueFn
	h.mu.RUnlock()
	if fn != nil {
		fn(ctx, conversationID, sessionID)
		return
	}
	// 若未单独注册 worker 回调，直接落表 im_assign_task 保证排队任务不丢
	enqueueAssignTaskDB(ctx, h.cfg, h.db, conversationID, sessionID)
}

// TransferToHuman 实现 port.IMHandoffPort，供 HTTP 接口或 Python Agent gRPC 工具回调触发转人工排队。
func (h *HandoffService) TransferToHuman(ctx context.Context, conversationID, customerID, _ string) (string, error) {
	dto, err := h.CustomerTransfer(ctx, customerID, conversationID)
	if err != nil {
		return "", err
	}
	return dto.Mode, nil
}

// CustomerTransfer 客户请求转人工：停用当前 AI 生成轮次并新开 QUEUEING 人工小会话。
func (h *HandoffService) CustomerTransfer(ctx context.Context, customerID, conversationID string) (*ConversationDTO, error) {
	var outDTO ConversationDTO
	var eventIDs []string

	err := h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := h.chat.mustLockConversation(tx, conversationID)
		if err != nil {
			return err
		}
		if locked.CustomerID != customerID {
			return errcode.Forbidden("没有会话权限")
		}
		now := time.Now()
		if err := h.chat.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}
		human, err := h.chat.lockOpenSessionTx(tx, locked.ConversationID, KindHuman, now)
		if err != nil {
			return err
		}
		if human != nil && isHumanServing(human) {
			return errcode.IllegalParam("当前不能转人工")
		}

		// 清理在途 AI 助手生成编号，避免旧流式分片或结果覆盖人工会话
		if agent, err := h.chat.lockOpenSessionTx(tx, locked.ConversationID, KindAgent, now); err == nil && agent != nil && agent.CurrentGenerationID != nil {
			agent.CurrentGenerationID = nil
			agent.UpdatedAt = now
			_ = tx.Model(&model.IMSession{}).Where("id = ?", agent.ID).Updates(map[string]any{
				"current_generation_id": nil,
				"updated_at":            now,
			}).Error
		}

		created, err := h.chat.insertSessionTx(ctx, tx, locked, KindHuman, ModeQueueing, nil, now)
		if err != nil {
			return err
		}
		if err := h.changeHumanTx(tx, locked, created, ModeQueueing, nil, NoticeTransfer, ws.AudienceCustomerAllStaff, ws.AudienceCustomerAllStaff, &eventIDs); err != nil {
			return err
		}
		outDTO = h.chat.buildConversationDTOTx(tx, *locked, *created, port.ActorCustomer, customerID)
		return nil
	})
	if err != nil {
		return nil, err
	}

	h.chat.notifyOutbox(eventIDs)
	h.enqueueIfAssignable(ctx, outDTO.ConversationID, outDTO.SessionID, outDTO.Mode, outDTO.AssignedStaffID)
	return &outDTO, nil
}

// StaffClaim 坐席接入排队会话。
func (h *HandoffService) StaffClaim(ctx context.Context, staffID, conversationID string) (*AdminConversationDTO, error) {
	staffName := h.lookupStaffDisplayName(ctx, staffID)
	return h.ClaimWithDisplayName(ctx, staffID, conversationID, staffName)
}

// ClaimWithDisplayName 按指定客服展示名称将 QUEUEING 会话切为 HUMAN_AGENT 接待态。
func (h *HandoffService) ClaimWithDisplayName(ctx context.Context, staffID, conversationID, staffName string) (*AdminConversationDTO, error) {
	notice := NoticeClaimed(staffName)
	var outDTO AdminConversationDTO
	var claimedSessionID string
	var eventIDs []string

	err := h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := h.chat.mustLockConversation(tx, conversationID)
		if err != nil {
			return err
		}
		now := time.Now()
		if err := h.chat.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}
		human, err := h.chat.lockOpenSessionTx(tx, locked.ConversationID, KindHuman, now)
		if err != nil {
			return err
		}
		if human == nil || human.Mode != ModeQueueing {
			return errcode.IllegalParam("会话已被其他坐席领取或不在排队中")
		}
		if human.AssignedStaffID != nil && *human.AssignedStaffID != "" && *human.AssignedStaffID != staffID {
			return errcode.IllegalParam("会话已分配给其他坐席")
		}

		excludeSessionID := ""
		if human.AssignedStaffID != nil && *human.AssignedStaffID == staffID {
			excludeSessionID = human.SessionID
		}
		if err := h.assertStaffCapacityTx(tx, staffID, now, excludeSessionID); err != nil {
			return err
		}
		if err := h.chat.insertMemberIgnoreTx(tx, conversationID, port.ActorStaff, staffID, now); err != nil {
			return err
		}

		sidCopy := staffID
		if err := h.changeHumanTx(tx, locked, human, ModeHumanAgent, &sidCopy, notice, ws.AudienceCustomerAllStaff, ws.AudienceCustomerAllStaff, &eventIDs); err != nil {
			return err
		}
		claimedSessionID = human.SessionID
		outDTO = h.chat.buildSingleAdminConversationDTOTx(tx, *locked, *human, staffID)
		return nil
	})
	if err != nil {
		return nil, err
	}

	if claimedSessionID != "" {
		now := time.Now()
		_ = h.db.WithContext(ctx).Model(&model.IMAssignTask{}).
			Where("session_id = ? AND status <> ?", claimedSessionID, "CANCELLED").
			Updates(map[string]any{
				"status":      "ASSIGNED",
				"staff_id":    staffID,
				"lease_until": nil,
				"lease_owner": nil,
				"updated_at":  now,
			}).Error
	}
	h.chat.notifyOutbox(eventIDs)
	return &outDTO, nil
}

// StaffTransfer 坐席转交当前接待会话；targetStaffID 为空时退回排队队列。
func (h *HandoffService) StaffTransfer(ctx context.Context, staffID, conversationID, targetStaffID string) (*AdminConversationDTO, error) {
	targetStaffID = strings.TrimSpace(targetStaffID)
	if targetStaffID != "" {
		if targetStaffID == staffID {
			return nil, errcode.IllegalParam("不能转交给自己")
		}
		if !IsValidID(targetStaffID) {
			return nil, errcode.IllegalParam("坐席不存在")
		}
		var targetUser model.AdminUser
		if err := h.db.WithContext(ctx).Where("user_id = ? AND status = 1", targetStaffID).First(&targetUser).Error; err != nil {
			return nil, errcode.IllegalParam("坐席不存在")
		}
	}

	var outDTO AdminConversationDTO
	var eventIDs []string

	err := h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := h.chat.mustLockConversation(tx, conversationID)
		if err != nil {
			return err
		}
		now := time.Now()
		if err := h.chat.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}
		human, err := h.chat.lockOpenSessionTx(tx, locked.ConversationID, KindHuman, now)
		if err != nil {
			return err
		}
		if human == nil || human.Mode != ModeHumanAgent || human.AssignedStaffID == nil || *human.AssignedStaffID != staffID {
			return errcode.Forbidden("没有接待权限")
		}

		if targetStaffID == "" {
			if err := h.changeHumanTx(tx, locked, human, ModeQueueing, nil, NoticeRequeue, ws.AudienceCustomer, ws.AudienceCustomerAllStaff, &eventIDs); err != nil {
				return err
			}
		} else {
			if err := h.assertStaffCapacityTx(tx, targetStaffID, now, ""); err != nil {
				return err
			}
			if err := h.chat.insertMemberIgnoreTx(tx, conversationID, port.ActorStaff, targetStaffID, now); err != nil {
				return err
			}
			tCopy := targetStaffID
			if err := h.changeHumanTx(tx, locked, human, ModeHumanAgent, &tCopy, NoticeHanded, ws.AudienceCustomerAllStaff, ws.AudienceCustomerAllStaff, &eventIDs); err != nil {
				return err
			}
		}
		outDTO = h.chat.buildSingleAdminConversationDTOTx(tx, *locked, *human, staffID)
		return nil
	})
	if err != nil {
		return nil, err
	}

	h.chat.notifyOutbox(eventIDs)
	h.enqueueIfAssignable(ctx, outDTO.ConversationID, outDTO.SessionID, outDTO.Mode, outDTO.AssignedStaffID)
	return &outDTO, nil
}

// StaffClose 坐席结束当前人工小会话，并自动确保客户具备可用的智能助手小会话。
func (h *HandoffService) StaffClose(ctx context.Context, staffID, conversationID string) (*AdminConversationDTO, error) {
	var outDTO AdminConversationDTO
	var closedSessionID string
	var eventIDs []string

	err := h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := h.chat.mustLockConversation(tx, conversationID)
		if err != nil {
			return err
		}
		now := time.Now()
		if err := h.chat.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}
		human, err := h.chat.lockOpenSessionTx(tx, locked.ConversationID, KindHuman, now)
		if err != nil {
			return err
		}
		if human == nil || human.Mode != ModeHumanAgent || human.AssignedStaffID == nil || *human.AssignedStaffID != staffID {
			return errcode.Forbidden("没有接待权限")
		}

		sidCopy := staffID
		if err := h.changeHumanTx(tx, locked, human, ModeClosed, &sidCopy, NoticeClosed, ws.AudienceCustomerAllStaff, ws.AudienceCustomerAllStaff, &eventIDs); err != nil {
			return err
		}
		closedSessionID = human.SessionID
		if _, _, err := h.chat.ensureAgentSessionTx(ctx, tx, locked, time.Now()); err != nil {
			return err
		}
		outDTO = h.chat.buildSingleAdminConversationDTOTx(tx, *locked, *human, staffID)
		return nil
	})
	if err != nil {
		return nil, err
	}

	if closedSessionID != "" {
		_ = h.db.WithContext(ctx).Model(&model.IMAssignTask{}).
			Where("session_id = ? AND status = ?", closedSessionID, "PENDING").
			Updates(map[string]any{
				"status":      "CANCELLED",
				"lease_until": nil,
				"lease_owner": nil,
				"updated_at":  time.Now(),
			}).Error
	}
	h.chat.notifyOutbox(eventIDs)
	return &outDTO, nil
}

// NotifyQueued 向仍在排队中的客户下发系统安抚提示（如等待超时提示）。
func (h *HandoffService) NotifyQueued(ctx context.Context, conversationID, text string) (bool, error) {
	if !IsValidID(conversationID) {
		return false, nil
	}
	body, err := RequireText(text, h.chat.messageMaxLength())
	if err != nil {
		return false, err
	}

	var eventIDs []string
	err = h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := h.chat.mustLockConversation(tx, conversationID)
		if err != nil {
			return err
		}
		now := time.Now()
		if err := h.chat.expireSessionsLocked(tx, locked.ConversationID, now); err != nil {
			return err
		}
		human, err := h.chat.lockOpenSessionTx(tx, locked.ConversationID, KindHuman, now)
		if err != nil || human == nil || human.Mode != ModeQueueing {
			return err
		}
		if _, err := h.chat.appendMessageTx(tx, locked, human, appendMsgParams{
			SenderType:  SenderSystem,
			SenderID:    SystemSenderID,
			MessageType: MsgTypeSystem,
			Text:        body,
			Audience:    ws.AudienceCustomer,
		}, &eventIDs); err != nil {
			return err
		}
		return h.chat.saveSessionAndConvTx(tx, human, locked)
	})
	if err != nil {
		return false, err
	}
	h.chat.notifyOutbox(eventIDs)
	return len(eventIDs) > 0, nil
}

func (h *HandoffService) changeHumanTx(
	tx *gorm.DB,
	conv *model.IMConversation,
	sess *model.IMSession,
	mode string,
	assignedStaffID *string,
	notice, noticeAudience, stateAudience string,
	eventIDs *[]string,
) error {
	now := time.Now()
	sess.Mode = mode
	sess.AssignedStaffID = assignedStaffID
	sess.CurrentGenerationID = nil
	if mode == ModeClosed {
		sess.Status = StatusEnded
		sess.EndedAt = &now
	}

	if _, err := h.chat.appendMessageTx(tx, conv, sess, appendMsgParams{
		SenderType:  SenderSystem,
		SenderID:    SystemSenderID,
		MessageType: MsgTypeSystem,
		Text:        notice,
		Audience:    noticeAudience,
	}, eventIDs); err != nil {
		return err
	}

	if err := h.chat.saveSessionAndConvTx(tx, sess, conv); err != nil {
		return err
	}

	staffStr := ""
	if assignedStaffID != nil {
		staffStr = *assignedStaffID
	}
	convEvent := ws.BuildConversationUpdated(ws.ConversationWire{
		ConversationID:  conv.ConversationID,
		SessionID:       sess.SessionID,
		CustomerID:      conv.CustomerID,
		Mode:            sess.Mode,
		AssignedStaffID: sess.AssignedStaffID,
	})
	evID, err := h.chat.saveOutboxTx(tx, ws.EventConversationUpdated, conv.ConversationID,
		ws.BuildOutboxPayload(stateAudience, conv.CustomerID, staffStr, nil, "", convEvent), now)
	if err != nil {
		return err
	}
	if eventIDs != nil {
		*eventIDs = append(*eventIDs, evID)
	}
	return nil
}

func (h *HandoffService) assertStaffCapacityTx(tx *gorm.DB, staffID string, now time.Time, excludeSessionID string) error {
	defaultProfile := model.IMStaffProfile{
		StaffID:   staffID,
		Status:    StaffStatusAvailable,
		Capacity:  DefaultStaffCapacity,
		Priority:  DefaultStaffPriority,
		CreatedAt: now,
		UpdatedAt: now,
	}
	_ = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&defaultProfile).Error

	var profile model.IMStaffProfile
	_ = LockForUpdate(tx).Where("staff_id = ?", staffID).First(&profile).Error
	capacity := profile.Capacity
	if capacity <= 0 {
		capacity = DefaultStaffCapacity
	}

	var servingSessions []model.IMSession
	_ = LockForUpdate(tx).
		Where("session_kind = ? AND status = ? AND expires_at > ? AND assigned_staff_id = ? AND mode IN ?",
			KindHuman, StatusOpen, now, staffID, []string{ModeHumanAgent, ModeQueueing}).
		Find(&servingSessions).Error

	serving := 0
	for _, s := range servingSessions {
		if excludeSessionID != "" && s.SessionID == excludeSessionID {
			continue
		}
		serving++
	}
	if serving >= capacity {
		return errcode.IllegalParam("接待已满")
	}

	return tx.Model(&model.IMStaffProfile{}).Where("staff_id = ?", staffID).Updates(map[string]any{
		"last_assigned_at": now,
		"updated_at":       now,
	}).Error
}

func (h *HandoffService) lookupStaffDisplayName(ctx context.Context, staffID string) string {
	var user model.AdminUser
	if err := h.db.WithContext(ctx).Where("user_id = ?", staffID).First(&user).Error; err == nil {
		if name := strings.TrimSpace(user.Nickname); name != "" {
			return name
		}
		return strings.TrimSpace(user.Email)
	}
	return ""
}
