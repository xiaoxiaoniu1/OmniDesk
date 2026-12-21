package im

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
)

var allowedMediaTypes = map[string]string{
	"image/jpeg":      ".jpg",
	"image/png":       ".png",
	"image/gif":       ".gif",
	"image/webp":      ".webp",
	"video/mp4":       ".mp4",
	"video/webm":      ".webm",
	"video/quicktime": ".mov",
}

const (
	maxImageBytes = 20 * 1024 * 1024
	maxVideoBytes = 200 * 1024 * 1024
)

// AttachmentService 管理聊天图片与视频附件的直传凭证签发、完成确认、签名访问链接生成及过期回收。
type AttachmentService struct {
	db     *gorm.DB
	signer *kodo.Signer
	chat   *ChatService
}

func signerOrDefault(cfg *config.Config, signer *kodo.Signer) *kodo.Signer {
	if signer != nil {
		return signer
	}
	if cfg != nil {
		return kodo.NewSigner(cfg.Kodo)
	}
	return kodo.NewSigner(config.KodoConfig{})
}

// NewAttachmentService 创建聊天媒体附件服务。
func NewAttachmentService(cfg *config.Config, db *gorm.DB, signer *kodo.Signer, chat *ChatService) *AttachmentService {
	return &AttachmentService{db: db, signer: signerOrDefault(cfg, signer), chat: chat}
}

// Initiate 校验会话归属与媒体类型/大小限制，签发七牛云 Kodo 浏览器直传凭证。
func (s *AttachmentService) Initiate(ctx context.Context, customerID, conversationID, name, mime string, size int64) (*AttachmentUploadDTO, error) {
	conversationID = strings.TrimSpace(conversationID)
	if err := s.chat.CheckReadable(ctx, port.ActorCustomer, customerID, conversationID); err != nil {
		return nil, err
	}

	mime = strings.TrimSpace(mime)
	name = strings.TrimSpace(name)
	ext, ok := allowedMediaTypes[mime]
	limit := int64(maxVideoBytes)
	if strings.HasPrefix(mime, "image/") {
		limit = maxImageBytes
	}
	if !ok || size <= 0 || size > limit || name == "" || utf8.RuneCountInString(name) > 255 {
		return nil, errcode.IllegalParam("支持 JPG、PNG、GIF、WebP 图片（20MB 内）及 MP4、WebM、MOV 视频（200MB 内）")
	}

	attID := ids.NewID()
	objectKey := "chat/" + conversationID + "/" + attID + ext
	uploadToken := s.signer.UploadToken(objectKey, size, 15*time.Minute)
	uploadURL := s.signer.UploadURL()

	row := model.IMAttachment{
		AttachmentID:   attID,
		ConversationID: conversationID,
		CustomerID:     customerID,
		Bucket:         s.signer.Bucket(),
		ObjectKey:      objectKey,
		Name:           name,
		Mime:           mime,
		Size:           size,
		State:          "UPLOADING",
		CreatedAt:      time.Now(),
	}
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return nil, errcode.Internal("创建附件记录失败")
	}

	return &AttachmentUploadDTO{
		ID:        attID,
		Key:       objectKey,
		Token:     uploadToken,
		UploadURL: uploadURL,
	}, nil
}

// Complete 确认客户端直传完成并将附件状态置为 READY，供后续发送消息时绑定。

func (s *AttachmentService) Complete(ctx context.Context, customerID, attachmentID string) (*AttachmentDTO, error) {
	attachmentID = strings.TrimSpace(attachmentID)
	var att model.IMAttachment
	err := s.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		if err := LockForUpdate(db).Where("attachment_id = ?", attachmentID).Take(&att).Error; err != nil {
			return missingAs(err, errcode.Forbidden("没有附件权限"))
		}
		if att.CustomerID != customerID {
			return errcode.Forbidden("没有附件权限")
		}
		switch att.State {
		case "READY":
			return nil
		case "UPLOADING":
			return db.Model(&att).Update("state", "READY").Error
		default:
			return errcode.IllegalParam("附件已过期，请重新选择")
		}
	})
	if err != nil {
		return nil, err
	}
	return &AttachmentDTO{ID: att.AttachmentID, Name: att.Name, Mime: att.Mime, Size: att.Size}, nil
}

func (s *AttachmentService) readyAttachment(ctx context.Context, id string) (*model.IMAttachment, error) {
	var att model.IMAttachment
	err := s.db.WithContext(ctx).Where("attachment_id = ? AND state = ?", strings.TrimSpace(id), "READY").Take(&att).Error
	if err != nil {
		return nil, missingAs(err, errcode.IllegalParam("附件不存在"))
	}
	return &att, nil
}

// ReadURL 按客户或坐席的会话历史权限签发私有下载链接。
func (s *AttachmentService) ReadURL(ctx context.Context, actorType, actorID, attachmentID string) (string, error) {
	att, err := s.readyAttachment(ctx, attachmentID)
	if err != nil {
		return "", err
	}
	if err := s.chat.CheckReadable(ctx, actorType, actorID, att.ConversationID); err != nil {
		return "", err
	}
	if (att.MessageID == nil || *att.MessageID == "") && (actorType != port.ActorCustomer || att.CustomerID != actorID) {
		return "", errcode.Forbidden("附件尚未发送")
	}
	return s.signer.PrivateDownloadURL(att.ObjectKey, 7*24*time.Hour), nil
}

// ReadURLForStaffWorkOrder 供工单详情页按后台坐席身份签发已发送附件的短期只读链接。
func (s *AttachmentService) ReadURLForStaffWorkOrder(ctx context.Context, staffID, attachmentID string) (string, error) {
	if !IsValidID(staffID) {
		return "", errcode.Forbidden("仅后台坐席可预览工单附件")
	}

	att, err := s.readyAttachment(ctx, attachmentID)
	if err != nil {
		return "", err
	}
	if att.MessageID == nil || strings.TrimSpace(*att.MessageID) == "" {
		return "", errcode.IllegalParam("附件不存在")
	}
	return s.signer.PrivateDownloadURL(att.ObjectKey, 2*time.Hour), nil
}

// CleanupExpired 分批删除孤立附件，真正删除时再次校验绑定，避免与发送竞争。
func (s *AttachmentService) CleanupExpired(ctx context.Context) (int, error) {
	db := s.db.WithContext(ctx)
	cutoff := time.Now().Add(-24 * time.Hour)
	var keys []string
	if err := db.Model(&model.IMAttachment{}).Where("message_id IS NULL AND created_at < ?", cutoff).
		Order("created_at,attachment_id").Limit(50).Pluck("attachment_id", &keys).Error; err != nil || len(keys) == 0 {
		return 0, err
	}
	res := db.Where("attachment_id IN ? AND message_id IS NULL AND created_at < ?", keys, cutoff).Delete(&model.IMAttachment{})
	return int(res.RowsAffected), res.Error
}
