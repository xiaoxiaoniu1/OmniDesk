package faq

import (
	"context"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func setStatus(item *model.FAQItem, status string, now time.Time) {
	item.Status, item.UpdatedAt = status, now
	if status == "ENABLED" {
		item.NeedReview = false
		item.QualityFlags = stripQualityFlag(item.QualityFlags, "STALE")
	}
}

// AdminChangeStatus 单独停用只改状态，启用才清除复核和过期标记。
func (s *Service) AdminChangeStatus(ctx context.Context, faqID, status, operatorID string) (*ItemResponse, error) {
	normalized, err := normalizeFAQStatus(status)
	if err != nil {
		return nil, err
	}
	var response *ItemResponse
	err = s.changeIndex(ctx, func(tx *gorm.DB) error {
		row, err := requireFAQItem(tx.Clauses(clause.Locking{Strength: "UPDATE"}), faqID)
		if err != nil {
			return err
		}
		setStatus(row, normalized, time.Now())
		if err := tx.Model(row).Select("status", "need_review", "quality_flags", "updated_at").Updates(row).Error; err != nil {
			return err
		}
		response, err = withVariants(tx, *row)
		return err
	})
	if err != nil {
		return nil, err
	}
	return response, nil
}

// AdminBatchReview 明确完成复核，停用也清除待复核标记。按清理后的标记合并更新。
func (s *Service) AdminBatchReview(ctx context.Context, faqIDs []string, status, operatorID string) (int, error) {
	ids := dedupStrings(faqIDs)
	if len(ids) == 0 {
		return 0, errcode.IllegalParam("请至少选择一条词条")
	}
	normalized, err := normalizeFAQStatus(status)
	if err != nil {
		return 0, err
	}
	affected := 0
	err = s.changeIndex(ctx, func(tx *gorm.DB) error {
		now := time.Now()
		if normalized == "DISABLED" {
			res := tx.Model(&model.FAQItem{}).Where("faq_id IN ?", ids).
				Updates(map[string]any{"status": normalized, "need_review": false, "updated_at": now})
			affected = int(res.RowsAffected)
			return res.Error
		}
		var rows []model.FAQItem
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "quality_flags").
			Where("faq_id IN ?", ids).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		groups := make(map[string][]int64)
		for _, row := range rows {
			flags := stripQualityFlag(row.QualityFlags, "STALE")
			groups[flags] = append(groups[flags], row.ID)
		}
		for flags, group := range groups {
			res := tx.Model(&model.FAQItem{}).Where("id IN ?", group).Updates(map[string]any{
				"status": normalized, "need_review": false, "quality_flags": flags, "updated_at": now,
			})
			if res.Error != nil {
				return res.Error
			}
			affected += int(res.RowsAffected)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

func stripQualityFlag(flags, target string) string {
	if strings.TrimSpace(flags) == "" {
		return ""
	}
	parts := strings.Split(flags, ",")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t != "" && !strings.EqualFold(t, target) {
			kept = append(kept, t)
		}
	}
	return strings.Join(kept, ",")
}

func dedupStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; !dup {
			seen[t] = struct{}{}
			out = append(out, t)
		}
	}
	return out
}
