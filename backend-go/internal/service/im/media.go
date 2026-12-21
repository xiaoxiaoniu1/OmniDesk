package im

import (
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"gorm.io/gorm"
)

func (s *ChatService) prepareAttachmentsTx(
	tx *gorm.DB,
	actorType, actorID, conversationID string,
	attachmentIDs []string,
) ([]ws.AttachmentWire, string, *string, error) {
	if len(attachmentIDs) == 0 {
		return nil, MsgTypeText, nil, nil
	}
	if actorType != port.ActorCustomer || len(attachmentIDs) > 10 {
		return nil, "", nil, errcode.IllegalParam("附件参数不合法")
	}

	seen := make(map[string]bool, len(attachmentIDs))
	for _, id := range attachmentIDs {
		if !IsValidID(id) || seen[id] {
			return nil, "", nil, errcode.IllegalParam("附件参数不合法")
		}
		seen[id] = true
	}
	// 按主键顺序一次锁定整个批次，构造消息时恢复前端选择的顺序。
	var rows []model.IMAttachment
	err := LockForUpdate(tx).Where("attachment_id IN ? AND conversation_id = ? AND customer_id = ?", attachmentIDs, conversationID, actorID).
		Order("attachment_id").Find(&rows).Error
	if err != nil {
		return nil, "", nil, err
	}
	if len(rows) != len(attachmentIDs) {
		return nil, "", nil, errcode.Forbidden("没有附件权限")
	}
	byID := make(map[string]model.IMAttachment, len(rows))
	for _, att := range rows {
		if !seen[att.AttachmentID] || att.CustomerID != actorID || att.ConversationID != conversationID {
			return nil, "", nil, errcode.Forbidden("没有附件权限")
		}
		if att.State != "READY" || att.MessageID != nil {
			return nil, "", nil, errcode.IllegalParam("附件尚未就绪或已经发送")
		}
		byID[att.AttachmentID] = att
	}
	var images, videos int
	wires := make([]ws.AttachmentWire, 0, len(rows))
	for _, id := range attachmentIDs {
		att := byID[id]
		switch {
		case strings.HasPrefix(att.Mime, "image/"):
			images++
		case strings.HasPrefix(att.Mime, "video/"):
			videos++
		}
		wires = append(wires, ws.AttachmentWire{ID: att.AttachmentID, Name: att.Name, Mime: att.Mime, Size: att.Size})
	}
	msgType := MsgTypeImage
	switch {
	case videos == len(rows):
		if videos > 1 {
			return nil, "", nil, errcode.IllegalParam("每次最多发送 1 个视频")
		}
		msgType = MsgTypeVideo
	case images != len(rows):
		return nil, "", nil, errcode.IllegalParam("图片和视频请分开发送")
	}
	var url *string
	if len(rows) == 1 && rows[0].ObjectKey != "" {
		// 仅使用本地签名器，不在行锁内访问对象存储。
		u := s.signer.PrivateDownloadURL(rows[0].ObjectKey, 7*24*time.Hour)
		url = &u
	}
	return wires, msgType, url, nil
}

func bindAttachments(db *gorm.DB, ids []string, messageID string) error {
	if len(ids) == 0 {
		return nil
	}
	res := db.Model(&model.IMAttachment{}).
		Where("attachment_id IN ? AND state = ? AND message_id IS NULL", ids, "READY").
		Update("message_id", messageID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != int64(len(ids)) {
		return errcode.IllegalParam("附件已被使用")
	}
	return nil
}
