package prompt

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"maps"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"gorm.io/gorm"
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

// 12 个槽位从同一次查询生成，发布后只读，正文与版本摘要始终来自同一行。
type activeSet struct {
	contents, revisions map[string]string
	expires             time.Time
}

type Service struct {
	db      *gorm.DB
	active  atomic.Pointer[activeSet]
	loading chan struct{}
}

func NewService(db *gorm.DB) *Service {
	s := &Service{db: db, loading: make(chan struct{}, 1)}
	if err := s.Initialize(context.Background()); err != nil {
		logger.L().Warn("初始化系统提示词默认版本失败，将在按需查询时兜底")
	}
	return s
}

func (s *Service) invalidate() {
	// 每次提交使用新指针作为失效标记。较早发起的读取不能在提交后把旧值写回。
	s.active.Store(&activeSet{})
}

func (s *Service) readActive(ctx context.Context) (*activeSet, error) {
	if current := s.active.Load(); current != nil && time.Now().Before(current.expires) {
		return current, nil
	}
	select {
	case s.loading <- struct{}{}:
		defer func() { <-s.loading }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	for {
		current := s.active.Load()
		if current != nil && time.Now().Before(current.expires) {
			return current, nil
		}

		var rows []model.SystemPrompt
		if err := s.db.WithContext(ctx).Select("prompt_key", "content").Find(&rows).Error; err != nil {
			return nil, errcode.Internal("读取生效提示词失败")
		}
		next := &activeSet{
			contents:  make(map[string]string, len(allSpecs)),
			revisions: make(map[string]string, len(allSpecs)),
			expires:   time.Now().Add(activeCacheTTL),
		}
		for _, spec := range allSpecs {
			next.contents[string(spec.Key)] = spec.DefaultContent
		}
		for _, r := range rows {
			if _, ok := next.contents[r.PromptKey]; ok {
				next.contents[r.PromptKey] = r.Content
			}
		}
		for key, content := range next.contents {
			next.revisions[key] = RevisionOf(content)
		}
		if s.active.CompareAndSwap(current, next) {
			return next, nil
		}
	}
}

// ActivePrompts 返回调用方独占的正文和版本映射。
func (s *Service) ActivePrompts(ctx context.Context) (map[string]string, map[string]string, error) {
	set, err := s.readActive(ctx)
	if err != nil {
		return nil, nil, err
	}
	return maps.Clone(set.contents), maps.Clone(set.revisions), nil
}

func (s *Service) Current(ctx context.Context, key PromptKey) (string, string, error) {
	if _, ok := specByKey[key]; !ok {
		return "", "", errcode.IllegalParam("不存在的提示词类型")
	}
	set, err := s.readActive(ctx)
	if err != nil {
		return "", "", err
	}
	return set.contents[string(key)], set.revisions[string(key)], nil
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

// RevisionOf 计算提示词文本的 UTF-8 MD5 十六进制版本摘要。
func RevisionOf(content string) string {
	sum := md5.Sum([]byte(content))
	return hex.EncodeToString(sum[:])
}
