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

// SetEnqueueFunc 绑定排队任务提交后的通知回调。
func (h *HandoffService) SetEnqueueFunc(fn func(ctx context.Context, conversationID, sessionID string)) {
	h.mu.Lock()
	h.enqueueFn = fn
	h.mu.Unlock()
}

func (h *HandoffService) afterQueue(ctx context.Context, convID, sessionID string) {
	h.mu.RLock()
	fn := h.enqueueFn
	h.mu.RUnlock()
	if fn != nil {
		fn(ctx, convID, sessionID)
	}
}

// TransferToHuman 实现 port.IMHandoffPort，供 HTTP 接口或 Python Agent gRPC 工具回调触发转人工排队。
func (h *HandoffService) TransferToHuman(ctx context.Context, conversationID, customerID, _ string) (string, error) {
	dto, err := h.CustomerTransfer(ctx, customerID, conversationID)
	if err != nil {
		return "", err
	}
	return dto.Mode, nil
}

// CustomerTransfer 取消当前 AI 生成并创建排队中的人工小会话。
func (h *HandoffService) CustomerTransfer(ctx context.Context, customerID, conversationID string) (*ConversationDTO, error) {
	ttl := h.chat.dialogTTL(ctx, KindHuman)
	var dto *ConversationDTO
	err := h.chat.transact(ctx, conversationID, func(t *conversationTx) error {
		if t.conv.CustomerID != customerID {
			return errcode.Forbidden("没有会话权限")
		}
		if t.human != nil {
			return errcode.IllegalParam("当前不能转人工")
		}
		if t.agent != nil && t.agent.CurrentGenerationID != nil {
			if err := t.db.Model(t.agent).Update("current_generation_id", nil).Error; err != nil {
				return err
			}
		}
		human, err := t.createSession(KindHuman, ModeQueueing, ttl)
		if err != nil {
			return err
		}
		t.human = human
		if err := h.changeHuman(t, ModeQueueing, nil, NoticeTransfer); err != nil {
			return err
		}
		dto, err = customerView(t.db, t.conv, *human)
		return err
	})
	if err != nil {
		return nil, err
	}
	h.afterQueue(ctx, dto.ConversationID, dto.SessionID)
	return dto, nil
}

// StaffClaim 坐席接入排队会话。
func (h *HandoffService) StaffClaim(ctx context.Context, staffID, conversationID string) (*AdminConversationDTO, error) {
	name, err := staffName(h.db.WithContext(ctx), staffID)
	if err != nil {
		return nil, err
	}
	return h.ClaimWithDisplayName(ctx, staffID, conversationID, name)
}

// ClaimWithDisplayName 按指定展示名接入，手动接入只校验归属和接待容量。
func (h *HandoffService) ClaimWithDisplayName(ctx context.Context, staffID, conversationID, staffName string) (*AdminConversationDTO, error) {
	return h.staffAction(ctx, staffID, conversationID, func(t *conversationTx) error {
		if t.human == nil || t.human.Mode != ModeQueueing {
			return errcode.IllegalParam("会话已被其他坐席领取或不在排队中")
		}
		if owner := staffIDOf(t.human); owner != "" && owner != staffID {
			return errcode.IllegalParam("会话已分配给其他坐席")
		}
		return h.assignStaff(t, staffID, NoticeClaimed(staffName), false)
	})
}

// StaffTransfer 坐席转交当前接待会话，空目标表示退回队列。
func (h *HandoffService) StaffTransfer(ctx context.Context, staffID, conversationID, targetStaffID string) (*AdminConversationDTO, error) {
	targetStaffID = strings.TrimSpace(targetStaffID)
	if targetStaffID == staffID && targetStaffID != "" {
		return nil, errcode.IllegalParam("不能转交给自己")
	}
	if targetStaffID != "" && !IsValidID(targetStaffID) {
		return nil, errcode.IllegalParam("坐席不存在")
	}
	dto, err := h.staffAction(ctx, staffID, conversationID, func(t *conversationTx) error {
		if err := t.requireServing(staffID); err != nil {
			return err
		}
		if targetStaffID == "" {
			return h.changeHuman(t, ModeQueueing, nil, NoticeRequeue)
		}
		return h.assignStaff(t, targetStaffID, NoticeHanded, false)
	})
	if err == nil && targetStaffID == "" {
		h.afterQueue(ctx, dto.ConversationID, dto.SessionID)
	}
	return dto, err
}

// StaffClose 结束人工小会话，复用或补建客户的助手小会话。
func (h *HandoffService) StaffClose(ctx context.Context, staffID, conversationID string) (*AdminConversationDTO, error) {
	ttl := h.chat.dialogTTL(ctx, KindAgent)
	return h.staffAction(ctx, staffID, conversationID, func(t *conversationTx) error {
		if err := t.requireServing(staffID); err != nil {
			return err
		}
		if err := h.changeHuman(t, ModeClosed, &staffID, NoticeClosed); err != nil {
			return err
		}
		if t.agent == nil {
			_, err := t.createSession(KindAgent, ModeAIAgent, ttl)
			return err
		}
		return nil
	})
}

func (h *HandoffService) staffAction(ctx context.Context, staffID, conversationID string, action func(*conversationTx) error) (*AdminConversationDTO, error) {
	var dto *AdminConversationDTO
	err := h.chat.transact(ctx, conversationID, func(t *conversationTx) error {
		if err := action(t); err != nil {
			return err
		}
		view, err := t.adminView(staffID)
		dto = view
		return err
	})
	if err != nil {
		return nil, err
	}
	return dto, nil
}

func (h *HandoffService) assignStaff(t *conversationTx, staffID, notice string, automatic bool) error {
	if err := reserveCapacity(t, staffID, automatic); err != nil {
		return err
	}
	if err := addMember(t.db, t.conv.ConversationID, port.ActorStaff, staffID, t.now); err != nil {
		return err
	}
	return h.changeHuman(t, ModeHumanAgent, &staffID, notice)
}

// notice 与状态帧保持原有受众。退回排队的提示只给客户，状态仍同步所有坐席。
func (h *HandoffService) changeHuman(t *conversationTx, mode string, assigned *string, notice string) error {
	human := t.human
	human.Mode = mode
	human.AssignedStaffID = assigned
	human.CurrentGenerationID = nil
	if mode == ModeClosed {
		human.Status = StatusEnded
		human.EndedAt = &t.now
	}
	if err := syncAssignment(t.db, human, t.now, assignmentEnabled(h.cfg)); err != nil {
		return err
	}
	audience := ws.AudienceCustomerAllStaff
	if IsHiddenFromStaff(notice) {
		audience = ws.AudienceCustomer
	}
	if err := t.systemNotice(notice, audience); err != nil {
		return err
	}
	event := ws.BuildConversationUpdated(ws.ConversationWire{
		ConversationID: t.conv.ConversationID, SessionID: human.SessionID, CustomerID: t.conv.CustomerID,
		Mode: human.Mode, AssignedStaffID: assigned,
	})
	return t.emit(event, ws.AudienceCustomerAllStaff, staffIDOf(human), "", nil)
}

func (t *conversationTx) systemNotice(body, audience string) error {
	msg := model.IMMessage{SenderType: SenderSystem, SenderID: SystemSenderID, MessageType: MsgTypeSystem}
	_, err := t.appendMessage(t.human, msg, ContentPayloadOptions{Text: body}, audience)
	return err
}

// NotifyQueued 只向仍在排队的客户推送提示。
func (h *HandoffService) NotifyQueued(ctx context.Context, conversationID, text string) (bool, error) {
	return h.notifyQueued(ctx, conversationID, text, nil, time.Time{})
}

func (h *HandoffService) notifyQueued(ctx context.Context, conversationID, text string, task *model.IMAssignTask, deadline time.Time) (bool, error) {
	if !IsValidID(conversationID) {
		return false, nil
	}
	body, err := RequireText(text, h.chat.messageMaxLength())
	if err != nil {
		return false, err
	}
	sent := false
	err = h.chat.transact(ctx, conversationID, func(t *conversationTx) error {
		if t.human == nil || t.human.Mode != ModeQueueing {
			return nil
		}
		if task != nil {
			// 同一轮排队只提醒一次。标记和系统消息共同提交，失败可重试。
			if t.human.SessionID != task.SessionID {
				return nil
			}
			res := t.db.Model(&model.IMAssignTask{}).
				Where("task_id = ? AND session_id = ? AND status = ?", task.TaskID, task.SessionID, taskPending).
				Where("notified = 0 AND queued_at <= ?", deadline).
				Update("notified", 1)
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
		}
		sent = true
		return t.systemNotice(body, ws.AudienceCustomer)
	})
	return sent && err == nil, err
}
