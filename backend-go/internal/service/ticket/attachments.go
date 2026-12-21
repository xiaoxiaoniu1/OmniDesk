package ticket

import (
	"slices"
	"strings"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 按字段定义顺序汇总附件。业务摘要计算需要排序时另取副本，保持展示顺序。
func attachmentIDs(rules []fieldRule, fields map[string]any) []string {
	ids := []string{}
	for _, rule := range rules {
		if rule.kind != attachmentField {
			continue
		}
		for _, id := range extractStringSlice(fields[rule.name]) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func loadAttachments(db *gorm.DB, ids []string) (map[string]model.IMAttachment, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []model.IMAttachment
	if err := db.Where("attachment_id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	byID := make(map[string]model.IMAttachment, len(rows))
	for _, row := range rows {
		byID[row.AttachmentID] = row
	}
	return byID, nil
}

// 一次锁定并校验本次提交的所有关联，直到工单和事件一起提交。
func checkAttachments(tx *gorm.DB, actor ActorContext, rules []fieldRule, fields map[string]any, problems map[string]string) {
	ids := attachmentIDs(rules, fields)
	if len(ids) == 0 {
		return
	}
	rows, err := loadAttachments(tx.Clauses(clause.Locking{Strength: "SHARE"}), ids)
	for _, r := range rules {
		if r.kind != attachmentField {
			continue
		}
		list, _ := fields[r.name].([]string)
		for _, id := range list {
			if err != nil {
				problems[r.name] = "附件校验失败"
				break
			}
			if problem := attachmentProblem(rows[id], id, actor, r.mediaPrefix); problem != "" {
				problems[r.name] = problem
				break
			}
		}
	}
}

func attachmentProblem(row model.IMAttachment, id string, actor ActorContext, prefix string) string {
	switch {
	case row.AttachmentID == "":
		return "附件不存在：" + id
	case row.CustomerID != actor.CustomerID:
		return "无权引用非本人上传的附件：" + id
	case actor.ConversationID != "" && row.ConversationID != "" && row.ConversationID != actor.ConversationID:
		return "附件不属于当前会话：" + id
	case row.State != "READY":
		return "附件尚未完成上传确认：" + id
	case row.MessageID == nil || strings.TrimSpace(*row.MessageID) == "":
		return "附件尚未在会话消息中发送确认：" + id
	case !strings.HasPrefix(strings.ToLower(row.Mime), prefix):
		return "附件媒体类型不匹配，要求 " + prefix + "*"
	default:
		return ""
	}
}
