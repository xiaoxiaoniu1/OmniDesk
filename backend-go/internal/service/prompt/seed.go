package prompt

import (
	"context"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Initialize 批量补齐缺失的槽位和首版历史。重复启动不覆盖人工修改或重新启用已停用版本。
func (s *Service) Initialize(ctx context.Context) error {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		seeds := make([]model.SystemPrompt, 0, len(allSpecs))
		keys := make([]string, 0, len(allSpecs))
		for _, spec := range allSpecs {
			key := string(spec.Key)
			keys = append(keys, key)
			seeds = append(seeds, model.SystemPrompt{PromptKey: key, Content: spec.DefaultContent, UpdatedBy: "system", UpdatedAt: now})
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&seeds).Error; err != nil {
			return err
		}
		var current []model.SystemPrompt
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("prompt_key IN ?", keys).Order("prompt_key").Find(&current).Error; err != nil {
			return err
		}
		var types []string
		if err := tx.Model(&model.SystemPromptVersion{}).Distinct().Where("type IN ?", keys).Pluck("type", &types).Error; err != nil {
			return err
		}
		hasHistory := make(map[string]bool, len(types))
		for _, key := range types {
			hasHistory[key] = true
		}
		var versions []model.SystemPromptVersion
		for _, row := range current {
			key := PromptKey(row.PromptKey)
			upgrade := shouldAutoUpgradeIntentPrompt(key, &row)
			if !hasHistory[row.PromptKey] {
				first := model.SystemPromptVersion{ID: ids.NewID(), Type: row.PromptKey, Name: "初始版本",
					Content: row.Content, Enabled: 1, CreatedBy: row.UpdatedBy, CreatedAt: now}
				if upgrade {
					first.Enabled = 0
				}
				versions = append(versions, first)
			}
			if !upgrade {
				continue
			}
			if err := disableActive(tx, row.PromptKey); err != nil {
				return err
			}
			row.Content = specByKey[key].DefaultContent
			row.UpdatedAt = now
			if err := tx.Model(&row).Select("content", "updated_at").Updates(&row).Error; err != nil {
				return err
			}
			versions = append(versions, model.SystemPromptVersion{ID: ids.NewID(), Type: row.PromptKey, Name: "系统升级-工单意图",
				Content: row.Content, Enabled: 1, CreatedBy: "system", CreatedAt: now})
		}
		if len(versions) > 0 {
			return tx.Create(&versions).Error
		}
		return nil
	})
	if err == nil {
		s.invalidate()
	}
	return err
}

func shouldAutoUpgradeIntentPrompt(key PromptKey, current *model.SystemPrompt) bool {
	if key != KeyIntentClassify || current == nil || current.UpdatedBy != "system" {
		return false
	}
	return !strings.Contains(current.Content, "WORK_ORDER_INVOICE") ||
		!strings.Contains(current.Content, "WORK_ORDER_BUG") ||
		!strings.Contains(current.Content, "WORK_ORDER_QUERY")
}
