package prompt

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// List 查询指定类型（为空时返回全部类型）的提示词版本列表，按创建时间倒序。
func (s *Service) List(ctx context.Context, rawType string) ([]PromptVersionItem, error) {
	trimmedType := strings.TrimSpace(rawType)
	q := s.db.WithContext(ctx).Model(&model.SystemPromptVersion{})
	if trimmedType != "" {
		if _, ok := LookupSpec(trimmedType); !ok {
			return nil, errcode.IllegalParam("不存在的提示词类型")
		}
		q = q.Where("type = ?", trimmedType)
	}
	var rows []model.SystemPromptVersion
	if err := q.Order("created_at DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, errcode.Internal("查询提示词版本列表失败")
	}
	out := make([]PromptVersionItem, 0, len(rows))
	for _, row := range rows {
		out = append(out, toVersionItem(row))
	}
	return out, nil
}

// Create 新建未启用草稿版本，不覆盖当前线上生效版本。
func (s *Service) Create(ctx context.Context, rawType, rawName, rawContent, operatorID string) (*PromptVersionItem, error) {
	spec, ok := LookupSpec(strings.TrimSpace(rawType))
	if !ok {
		return nil, errcode.IllegalParam("不存在的提示词类型")
	}
	trimmedName := strings.TrimSpace(rawName)
	if trimmedName == "" || utf8.RuneCountInString(trimmedName) > maxPromptNameLen {
		return nil, errcode.IllegalParam("版本名称请填写 1 到 128 个字符")
	}
	trimmedContent := strings.TrimSpace(rawContent)
	if trimmedContent == "" || utf8.RuneCountInString(trimmedContent) > maxPromptContentLen {
		return nil, errcode.IllegalParam("提示词请填写 1 到 16000 个字符，且不能全为空白")
	}

	row := model.SystemPromptVersion{
		ID:        ids.NewID(),
		Type:      string(spec.Key),
		Name:      trimmedName,
		Content:   trimmedContent,
		Enabled:   0,
		CreatedBy: strings.TrimSpace(operatorID),
		CreatedAt: time.Now(),
	}
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return nil, errcode.Internal("创建提示词版本失败")
	}

	return versionResult(row, "系统提示词版本已创建", row.CreatedBy), nil
}

func versionResult(row model.SystemPromptVersion, action, operator string) *PromptVersionItem {
	item := toVersionItem(row)
	logger.L().Info(action, zap.String("type", item.Type), zap.String("versionId", item.ID),
		zap.String("revision", item.Revision), zap.String("operatorId", operator))
	return &item
}

func disableActive(tx *gorm.DB, key string) error {
	return tx.Model(&model.SystemPromptVersion{}).Where("type = ? AND enabled = 1", key).Update("enabled", 0).Error
}

// 先以当前表主键取得同一槽位的排他写锁，再切换版本。切换失败时当前表也一起回滚。
func (s *Service) publish(ctx context.Context, key, content, operator string, change func(*gorm.DB) error) error {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := model.SystemPrompt{PromptKey: key, Content: content, UpdatedBy: operator, UpdatedAt: time.Now()}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "prompt_key"}},
			DoUpdates: clause.AssignmentColumns([]string{"content", "updated_by", "updated_at"}),
		}).Create(&row).Error; err != nil {
			return err
		}
		return change(tx)
	})
	if err == nil {
		s.invalidate()
	}
	return err
}

// Activate 版本正文不可变。先停用再启用，兼容 MySQL 生成列 active_type 的唯一约束。
func (s *Service) Activate(ctx context.Context, id, operatorID string) (*PromptVersionItem, error) {
	row, err := s.findVersion(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, ok := LookupSpec(row.Type); !ok {
		return nil, errcode.IllegalParam("不存在的提示词类型")
	}
	op := strings.TrimSpace(operatorID)
	err = s.publish(ctx, row.Type, row.Content, op, func(tx *gorm.DB) error {
		if err := disableActive(tx, row.Type); err != nil {
			return err
		}
		res := tx.Model(&model.SystemPromptVersion{}).Where("id = ? AND type = ?", row.ID, row.Type).Update("enabled", 1)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errcode.IllegalParam("提示词版本不存在")
	}
	if err != nil {
		return nil, errcode.Internal("启用提示词版本失败")
	}
	row.Enabled = 1
	return versionResult(*row, "系统提示词版本已启用", op), nil
}

var errInactive = errors.New("prompt version already inactive")

// Disable 只停用指定版本。等待锁期间若已切换，回滚本次默认值写入，保留新版本。
func (s *Service) Disable(ctx context.Context, id, operatorID string) (*PromptVersionItem, error) {
	row, err := s.findVersion(ctx, id)
	if err != nil {
		return nil, err
	}
	if row.Enabled == 0 {
		item := toVersionItem(*row)
		return &item, nil
	}
	spec, ok := LookupSpec(row.Type)
	if !ok {
		return nil, errcode.IllegalParam("不存在的提示词类型")
	}
	op := strings.TrimSpace(operatorID)
	err = s.publish(ctx, row.Type, strings.TrimSpace(spec.DefaultContent), op, func(tx *gorm.DB) error {
		res := tx.Model(&model.SystemPromptVersion{}).Where("id = ? AND type = ? AND enabled = 1", row.ID, row.Type).Update("enabled", 0)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errInactive
		}
		return nil
	})
	row.Enabled = 0
	if errors.Is(err, errInactive) {
		item := toVersionItem(*row)
		return &item, nil
	}
	if err != nil {
		return nil, errcode.Internal("停用提示词版本失败")
	}
	return versionResult(*row, "系统提示词版本已停用并回退默认", op), nil
}

// ResetToDefault 基于代码内置的最新默认模板新建一条版本并原子启用。
func (s *Service) ResetToDefault(ctx context.Context, rawType, operatorID string) (*PromptVersionItem, error) {
	spec, ok := LookupSpec(strings.TrimSpace(rawType))
	if !ok {
		return nil, errcode.IllegalParam("不存在的提示词类型")
	}
	now := time.Now()
	op := strings.TrimSpace(operatorID)
	row := model.SystemPromptVersion{
		ID:        ids.NewID(),
		Type:      string(spec.Key),
		Name:      "系统默认（" + now.In(time.Local).Format("0102-1504") + "）",
		Content:   strings.TrimSpace(spec.DefaultContent),
		Enabled:   1,
		CreatedBy: op,
		CreatedAt: now,
	}

	err := s.publish(ctx, row.Type, row.Content, op, func(tx *gorm.DB) error {
		if err := disableActive(tx, row.Type); err != nil {
			return err
		}
		return tx.Create(&row).Error
	})
	if err != nil {
		return nil, errcode.Internal("恢复默认提示词失败")
	}
	return versionResult(row, "系统提示词已恢复出厂默认", op), nil
}

// Delete 删除未启用的草稿版本；启用中的版本禁止删除。
func (s *Service) Delete(ctx context.Context, id, operatorID string) error {
	row, err := s.findVersion(ctx, id)
	if err != nil {
		return err
	}
	if row.Enabled != 0 {
		return errcode.IllegalParam("当前启用中的版本不能删除，请先切换其他版本")
	}
	res := s.db.WithContext(ctx).
		Where("id = ? AND enabled = 0", row.ID).
		Delete(&model.SystemPromptVersion{})
	if res.Error != nil {
		return errcode.Internal("删除提示词版本失败")
	}
	if res.RowsAffected == 0 {
		return errcode.IllegalParam("当前版本状态已变化，无法删除")
	}
	logger.L().Info("未启用提示词草稿已删除",
		zap.String("type", row.Type),
		zap.String("versionId", row.ID),
		zap.String("operatorId", strings.TrimSpace(operatorID)),
	)
	return nil
}

func (s *Service) findVersion(ctx context.Context, id string) (*model.SystemPromptVersion, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return nil, errcode.IllegalParam("提示词版本不存在")
	}
	var row model.SystemPromptVersion
	err := s.db.WithContext(ctx).Where("id = ?", trimmed).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errcode.IllegalParam("提示词版本不存在")
	}
	if err != nil {
		return nil, errcode.Internal("查询提示词版本失败")
	}
	return &row, nil
}

func toVersionItem(row model.SystemPromptVersion) PromptVersionItem {
	label := row.Type
	if spec, ok := LookupSpec(row.Type); ok {
		label = spec.Label
	}
	return PromptVersionItem{
		ID:        row.ID,
		Type:      row.Type,
		Label:     label,
		Name:      row.Name,
		Content:   row.Content,
		Enabled:   row.Enabled != 0,
		Revision:  RevisionOf(row.Content),
		CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt,
	}
}
