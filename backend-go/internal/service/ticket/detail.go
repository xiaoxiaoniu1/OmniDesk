package ticket

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
)

func (s *Service) GetAdminOrderDetail(ctx context.Context, workOrderID int64, staffID string) (*AdminWorkOrderDetailResponse, error) {
	return s.adminDetail(ctx, workOrderID, staffID, nil)
}

func (s *Service) HandleAdminOrder(ctx context.Context, workOrderID int64, staffID string, req AdminWorkOrderHandleRequest) (*AdminWorkOrderDetailResponse, error) {
	req.Action = strings.ToUpper(strings.TrimSpace(req.Action))
	req.Progress = strings.TrimSpace(req.Progress)
	req.Result = strings.TrimSpace(req.Result)
	req.Note = strings.TrimSpace(req.Note)
	return s.adminDetail(ctx, workOrderID, staffID, &req)
}

// 详情、时间线和未读清零使用同一锁定版本。并发补充只会在本次读取完成后生效。
func (s *Service) adminDetail(ctx context.Context, id int64, staffID string, req *AdminWorkOrderHandleRequest) (*AdminWorkOrderDetailResponse, error) {
	staffID = strings.TrimSpace(staffID)
	if staffID == "" {
		return nil, errcode.Unauthorized("无法识别坐席身份")
	}
	if id <= 0 {
		return nil, errcode.IllegalParam("工单 ID 不合法")
	}
	if req != nil && req.Action == "" {
		return nil, errcode.IllegalParam("处理动作不能为空")
	}

	return inTransaction(s.db.WithContext(ctx), func(tx *gorm.DB) (*AdminWorkOrderDetailResponse, error) {
		order, err := lockedOrder(tx, id, "")
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("工单不存在")
		}
		if err != nil {
			return nil, err
		}
		if req != nil {
			if err := applyStaffAction(tx, order, staffID, *req); err != nil {
				return nil, err
			}
		}
		if order.UnreadCustomerUpdates > 0 {
			if err := tx.Model(order).UpdateColumn("unread_customer_updates", 0).Error; err != nil {
				return nil, err
			}
			order.UnreadCustomerUpdates = 0
		}
		return s.toAdminDetail(tx, order)
	})
}

func (s *Service) previews(tx *gorm.DB, order *model.WorkOrder) ([]AdminAttachmentItem, error) {
	ids := parseJSONStringList(order.AttachmentIDsJSON)
	byID, err := loadAttachments(tx, ids)
	if err != nil {
		return nil, err
	}
	items := make([]AdminAttachmentItem, 0, len(ids))
	for _, id := range ids {
		row, ok := byID[id]
		if !ok || row.State != "READY" || row.CustomerID != order.CustomerID {
			continue
		}
		items = append(items, AdminAttachmentItem{
			AttachmentID: row.AttachmentID,
			Name:         row.Name,
			Mime:         row.Mime,
			Size:         row.Size,
			PreviewURL:   s.kodoSigner.PrivateDownloadURL(row.ObjectKey, 15*time.Minute),
		})
	}
	return items, nil
}

func (s *Service) toAdminDetail(tx *gorm.DB, po *model.WorkOrder) (*AdminWorkOrderDetailResponse, error) {
	attachments, err := s.previews(tx, po)
	if err != nil {
		return nil, err
	}
	st := StatusFromDB(po.Status)
	payloadMap := parseJSONMap(po.PayloadJSON)

	var evRows []model.WorkOrderEvent
	if err := tx.Where("work_order_id = ?", po.ID).Order("id ASC").Find(&evRows).Error; err != nil {
		return nil, err
	}
	events := make([]AdminEventItem, 0, len(evRows))
	for _, ev := range evRows {
		events = append(events, AdminEventItem{
			EventID:         ev.EventID,
			EventType:       ev.EventType,
			ActorType:       ev.ActorType,
			ActorID:         ev.ActorID,
			SourceMessageID: ev.SourceMessageID,
			DiffJSON:        ev.DiffJSON,
			Note:            ev.Note,
			CreatedAt:       ev.CreatedAt,
		})
	}

	return &AdminWorkOrderDetailResponse{
		WorkOrderID:           po.ID,
		TicketNo:              po.TicketNo,
		CustomerID:            po.CustomerID,
		ConversationID:        po.ConversationID,
		SessionID:             po.SessionID,
		SourceMessageID:       po.SourceMessageID,
		Domain:                po.Domain,
		SceneCode:             po.SceneCode,
		SceneName:             po.SceneName,
		TitleSummary:          po.TitleSummary,
		ModuleName:            po.ModuleName,
		Status:                string(st),
		StatusName:            st.DisplayName(),
		Progress:              po.Progress,
		Result:                po.Result,
		Payload:               payloadMap,
		Attachments:           attachments,
		AssignedStaffID:       po.AssignedStaffID,
		CancelReason:          po.CancelReason,
		UnreadCustomerUpdates: po.UnreadCustomerUpdates,
		CreatedAt:             po.CreatedAt,
		UpdatedAt:             po.UpdatedAt,
		FinishedAt:            po.FinishedAt,
		Events:                events,
	}, nil
}
