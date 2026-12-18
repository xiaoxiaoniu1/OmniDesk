package prompt

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	maxPromptNameLen    = 128
	maxPromptContentLen = 16000
	activeCacheTTL      = 60 * time.Second
)

// 编译期断言实现 port.PromptReader。
var _ port.PromptReader = (*Service)(nil)

// PromptDefaultItem 表示某个模型槽位当前生效提示词与出厂默认模板的对照视图。
type PromptDefaultItem struct {
	Type           string
	Label          string
	DefaultContent string
	CurrentContent string
	MatchesDefault bool
	Revision       string
	UpdatedBy      *string
	UpdatedAt      *time.Time
}

// PromptVersionItem 表示一条不可变提示词版本。
type PromptVersionItem struct {
	ID        string
	Type      string
	Label     string
	Name      string
	Content   string
	Enabled   bool
	Revision  string
	CreatedBy string
	CreatedAt time.Time
}

type cachedPrompt struct {
	content   string
	revision  string
	expiresAt time.Time
}

// Service 提供系统提示词多版本管理、激活、回退与高频缓存读取，并实现 port.PromptReader。
type Service struct {
	db      *gorm.DB
	cacheMu sync.RWMutex
	cache   map[PromptKey]cachedPrompt
}

// NewService 创建系统提示词服务并幂等初始化内置默认提示词与初始版本。
func NewService(db *gorm.DB) *Service {
	s := &Service{
		db:    db,
		cache: make(map[PromptKey]cachedPrompt, len(allSpecs)),
	}
	if err := s.Initialize(context.Background()); err != nil {
		logger.L().Warn("初始化系统提示词默认版本失败，将在按需查询时兜底", zap.Error(err))
	}
	return s
}

// Initialize 幂等初始化各内置提示词槽位与初始版本，并对存量默认意图分类提示词做平滑升级。
func (s *Service) Initialize(ctx context.Context) error {
	for _, spec := range allSpecs {
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			now := time.Now()
			defaultRow := model.SystemPrompt{
				PromptKey: string(spec.Key),
				Content:   spec.DefaultContent,
				UpdatedBy: "system",
				UpdatedAt: now,
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "prompt_key"}},
				DoNothing: true,
			}).Create(&defaultRow).Error; err != nil {
				return err
			}

			current, err := lockCurrentRow(tx, string(spec.Key))
			if err != nil {
				return err
			}

			var versionCount int64
			if err := tx.Model(&model.SystemPromptVersion{}).
				Where("type = ?", string(spec.Key)).
				Count(&versionCount).Error; err != nil {
				return err
			}
			if versionCount == 0 {
				ver := model.SystemPromptVersion{
					ID:        ids.NewID(),
					Type:      string(spec.Key),
					Name:      "初始版本",
					Content:   current.Content,
					Enabled:   1,
					CreatedBy: current.UpdatedBy,
					CreatedAt: now,
				}
				return tx.Create(&ver).Error
			}
			if shouldAutoUpgradeIntentPrompt(spec.Key, current) {
				if err := tx.Model(&model.SystemPromptVersion{}).
					Where("type = ? AND enabled = 1", string(spec.Key)).
					Update("enabled", 0).Error; err != nil {
					return err
				}
				upgraded := model.SystemPromptVersion{
					ID:        ids.NewID(),
					Type:      string(spec.Key),
					Name:      "系统升级-工单意图",
					Content:   spec.DefaultContent,
					Enabled:   1,
					CreatedBy: "system",
					CreatedAt: now,
				}
				if err := tx.Create(&upgraded).Error; err != nil {
					return err
				}
				return upsertCurrentRow(tx, string(spec.Key), spec.DefaultContent, "system", now)
			}
			return nil
		})
		if err != nil {
			return err
		}
		s.invalidateCache(spec.Key)
	}
	return nil
}

// ActivePrompts 返回全部提示词槽位当前生效正文及 MD5 版本指纹，实现 port.PromptReader。
func (s *Service) ActivePrompts(ctx context.Context) (map[string]string, map[string]string, error) {
	contents := make(map[string]string, len(allSpecs))
	revisions := make(map[string]string, len(allSpecs))
	for _, spec := range allSpecs {
		content, rev, err := s.Current(ctx, spec.Key)
		if err != nil {
			return nil, nil, err
		}
		contents[string(spec.Key)] = content
		revisions[string(spec.Key)] = rev
	}
	return contents, revisions, nil
}

// Current 读取单个槽位当前生效提示词与版本号（优先命中 60 秒进程内缓存）。
func (s *Service) Current(ctx context.Context, key PromptKey) (string, string, error) {
	spec, ok := specByKey[key]
	if !ok {
		return "", "", errcode.IllegalParam("不存在的提示词类型")
	}
	now := time.Now()
	s.cacheMu.RLock()
	if item, hit := s.cache[key]; hit && now.Before(item.expiresAt) {
		s.cacheMu.RUnlock()
		return item.content, item.revision, nil
	}
	s.cacheMu.RUnlock()

	var row model.SystemPrompt
	err := s.db.WithContext(ctx).Where("prompt_key = ?", string(key)).First(&row).Error
	content := spec.DefaultContent
	if err == nil {
		content = row.Content
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", errcode.Internal("读取生效提示词失败")
	}
	rev := RevisionOf(content)

	s.cacheMu.Lock()
	s.cache[key] = cachedPrompt{
		content:   content,
		revision:  rev,
		expiresAt: now.Add(activeCacheTTL),
	}
	s.cacheMu.Unlock()
	return content, rev, nil
}

// Defaults 返回全部槽位当前生效内容与出厂默认模板对照列表。
func (s *Service) Defaults(ctx context.Context) ([]PromptDefaultItem, error) {
	var rows []model.SystemPrompt
	if err := s.db.WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, errcode.Internal("读取提示词默认对照失败")
	}
	byKey := make(map[string]model.SystemPrompt, len(rows))
	for _, r := range rows {
		byKey[r.PromptKey] = r
	}

	out := make([]PromptDefaultItem, 0, len(allSpecs))
	for _, spec := range allSpecs {
		rawContent := spec.DefaultContent
		var updatedBy *string
		var updatedAt *time.Time
		if row, ok := byKey[string(spec.Key)]; ok {
			rawContent = row.Content
			if row.UpdatedBy != "" {
				ub := row.UpdatedBy
				updatedBy = &ub
			}
			if !row.UpdatedAt.IsZero() {
				ut := row.UpdatedAt
				updatedAt = &ut
			}
		}
		currentTrimmed := strings.TrimSpace(rawContent)
		defaultTrimmed := strings.TrimSpace(spec.DefaultContent)
		out = append(out, PromptDefaultItem{
			Type:           string(spec.Key),
			Label:          spec.Label,
			DefaultContent: defaultTrimmed,
			CurrentContent: currentTrimmed,
			MatchesDefault: currentTrimmed == defaultTrimmed,
			Revision:       RevisionOf(rawContent),
			UpdatedBy:      updatedBy,
			UpdatedAt:      updatedAt,
		})
	}
	return out, nil
}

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
	item := toVersionItem(row)
	logger.L().Info("系统提示词版本已创建",
		zap.String("type", item.Type),
		zap.String("versionId", item.ID),
		zap.String("revision", item.Revision),
		zap.String("operatorId", row.CreatedBy),
	)
	return &item, nil
}

// Activate 在同一事务内先停用同类型其他版本，再启用目标版本并同步写入当前生效表。
func (s *Service) Activate(ctx context.Context, id, operatorID string) (*PromptVersionItem, error) {
	row, err := s.findVersion(ctx, id)
	if err != nil {
		return nil, err
	}
	spec, ok := LookupSpec(row.Type)
	if !ok {
		return nil, errcode.IllegalParam("不存在的提示词类型")
	}
	op := strings.TrimSpace(operatorID)

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockCurrentRow(tx, string(spec.Key)); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		// 必须先将同类型已启用版本置为 0，再将目标版本置为 1，兼容 MySQL active_type 唯一生成列与 SQLite
		if err := tx.Model(&model.SystemPromptVersion{}).
			Where("type = ? AND enabled = 1", string(spec.Key)).
			Update("enabled", 0).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.SystemPromptVersion{}).
			Where("id = ?", row.ID).
			Update("enabled", 1).Error; err != nil {
			return err
		}
		return upsertCurrentRow(tx, string(spec.Key), row.Content, op, time.Now())
	})
	if err != nil {
		return nil, errcode.Internal("启用提示词版本失败")
	}

	s.invalidateCache(spec.Key)
	row.Enabled = 1
	item := toVersionItem(*row)
	logger.L().Info("系统提示词版本已启用",
		zap.String("type", item.Type),
		zap.String("versionId", item.ID),
		zap.String("revision", item.Revision),
		zap.String("operatorId", op),
	)
	return &item, nil
}

// Disable 停用当前已启用版本并自动回退到系统内置默认模板。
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

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockCurrentRow(tx, string(spec.Key)); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err := tx.Model(&model.SystemPromptVersion{}).
			Where("type = ? AND enabled = 1", string(spec.Key)).
			Update("enabled", 0).Error; err != nil {
			return err
		}
		return upsertCurrentRow(tx, string(spec.Key), strings.TrimSpace(spec.DefaultContent), op, time.Now())
	})
	if err != nil {
		return nil, errcode.Internal("停用提示词版本失败")
	}

	s.invalidateCache(spec.Key)
	row.Enabled = 0
	item := toVersionItem(*row)
	logger.L().Info("系统提示词版本已停用并回退默认",
		zap.String("type", item.Type),
		zap.String("versionId", item.ID),
		zap.String("operatorId", op),
	)
	return &item, nil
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

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockCurrentRow(tx, string(spec.Key)); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err := tx.Model(&model.SystemPromptVersion{}).
			Where("type = ? AND enabled = 1", string(spec.Key)).
			Update("enabled", 0).Error; err != nil {
			return err
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		return upsertCurrentRow(tx, string(spec.Key), row.Content, op, now)
	})
	if err != nil {
		return nil, errcode.Internal("恢复默认提示词失败")
	}

	s.invalidateCache(spec.Key)
	item := toVersionItem(row)
	logger.L().Info("系统提示词已恢复出厂默认",
		zap.String("type", item.Type),
		zap.String("versionId", item.ID),
		zap.String("revision", item.Revision),
		zap.String("operatorId", op),
	)
	return &item, nil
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

// RevisionOf 计算提示词文本的 UTF-8 MD5 十六进制版本摘要。
func RevisionOf(content string) string {
	sum := md5.Sum([]byte(content))
	return hex.EncodeToString(sum[:])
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

func (s *Service) invalidateCache(key PromptKey) {
	s.cacheMu.Lock()
	delete(s.cache, key)
	s.cacheMu.Unlock()
}

func lockCurrentRow(tx *gorm.DB, promptKey string) (*model.SystemPrompt, error) {
	q := tx
	if tx.Dialector != nil && tx.Dialector.Name() == "mysql" {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var row model.SystemPrompt
	if err := q.Where("prompt_key = ?", promptKey).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func upsertCurrentRow(tx *gorm.DB, promptKey, content, updatedBy string, now time.Time) error {
	row := model.SystemPrompt{
		PromptKey: promptKey,
		Content:   content,
		UpdatedBy: updatedBy,
		UpdatedAt: now,
	}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "prompt_key"}},
		DoUpdates: clause.Assignments(map[string]any{
			"content":    content,
			"updated_by": updatedBy,
			"updated_at": now,
		}),
	}).Create(&row).Error
}

func shouldAutoUpgradeIntentPrompt(key PromptKey, current *model.SystemPrompt) bool {
	if key != KeyIntentClassify || current == nil || current.UpdatedBy != "system" {
		return false
	}
	return !strings.Contains(current.Content, "WORK_ORDER_INVOICE") ||
		!strings.Contains(current.Content, "WORK_ORDER_BUG") ||
		!strings.Contains(current.Content, "WORK_ORDER_QUERY")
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
