package knowledge

import (
	"context"
	"strings"
	"sync"
	"unicode/utf8"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxDocBytes   = 2 << 20
	maxKeyLen     = 2048
	maxKeywordLen = 200
)

// Option 配置知识库管理服务的可选依赖（如 Watchdog 分布式写锁）。
type Option func(*Service)

// WithRedisLock 注入分布式写锁管理器，使文档编辑保存与索引刷新全局互斥。
func WithRedisLock(locks *redislock.Manager) Option {
	return func(s *Service) {
		s.locks = locks
	}
}

// Service 通过 port.AiEnginePort 统一代理云端 RAG 知识文档管理与向量索引刷新。
type Service struct {
	aiEngine port.AiEnginePort
	locks    *redislock.Manager
	writing  sync.Mutex
}

// NewService 构造后台 RAG 知识库管理服务。
func NewService(aiEngine port.AiEnginePort, opts ...Option) *Service {
	svc := &Service{aiEngine: aiEngine}
	for _, fn := range opts {
		if fn != nil {
			fn(svc)
		}
	}
	return svc
}

func documentKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" || len(key) > maxKeyLen {
		return "", errcode.IllegalParam("知识文档路径无效")
	}
	return key, nil
}

// ListDocuments 游标分页或按关键词检索云端知识文档列表。
func (s *Service) ListDocuments(ctx context.Context, marker string, limit int, keyword string) (*PageResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.Internal("AI 引擎尚未连接")
	}
	if limit < 1 || limit > 100 || len(marker) > maxKeyLen {
		return nil, errcode.IllegalParam("分页参数无效")
	}
	kw := strings.TrimSpace(keyword)
	if utf8.RuneCountInString(kw) > maxKeywordLen {
		return nil, errcode.IllegalParam("搜索关键词不能超过 200 个字符")
	}

	resp, err := s.aiEngine.ListKnowledgeDocuments(ctx, &aiv1.ListKnowledgeDocumentsRequest{
		Marker: strings.TrimSpace(marker),
		Limit:  int32(limit),
		Prefix: kw,
	})
	if err != nil {
		return nil, mapGRPCError(err, "读取知识文档列表失败")
	}

	terms := strings.Fields(strings.ToLower(kw))
	items := make([]PageItem, 0, len(resp.GetItems()))
	for _, it := range resp.GetItems() {
		if len(terms) > 0 && !matchesAllTerms(it, terms) {
			continue
		}
		etag := strings.TrimSpace(it.GetEtag())
		if etag == "" {
			etag = syntheticEtag(it.GetKey(), it.GetUpdatedAt(), it.GetSize())
		}
		items = append(items, PageItem{
			Key:  it.GetKey(),
			Size: it.GetSize(),
			Etag: etag,
		})
	}

	var nextMarker *string
	if resp.GetHasMore() || len(terms) == 0 {
		nextMarker = optional(resp.GetNextMarker())
	}
	return &PageResponse{Items: items, NextMarker: nextMarker}, nil
}

// GetDocument 读取单篇云端知识文档正文与元数据。
func (s *Service) GetDocument(ctx context.Context, key string) (*DocumentResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.Internal("AI 引擎尚未连接")
	}

	trimmedKey, err := documentKey(key)
	if err != nil {
		return nil, err
	}
	doc, err := s.aiEngine.GetKnowledgeDocument(ctx, trimmedKey)
	if err != nil {
		return nil, mapGRPCError(err, "知识文档读取失败")
	}
	return toDocumentResponse(doc), nil
}

// SaveDocument 将原始 ETag 交给持有完整 Markdown 的引擎。由引擎在覆盖前做 CAS 并归档
// .history/<sha256(key)>/<old_etag>.md，发布切片沿用独立的刷新请求。
func (s *Service) SaveDocument(ctx context.Context, req SaveDocumentRequest) (*DocumentResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.Internal("AI 引擎尚未连接")
	}
	key, err := documentKey(req.Key)
	if err != nil {
		return nil, err
	}
	if len(req.Content) > maxDocBytes || strings.TrimSpace(req.Content) == "" || !utf8.ValidString(req.Content) {
		return nil, errcode.IllegalParam("正文不能为空，且 UTF-8 文档不能超过 2 MiB")
	}
	if len(req.Etag) > 256 {
		return nil, errcode.IllegalParam("文档版本标识过长")
	}
	saved, err := withWriteLease(ctx, s, "知识文档保存失败", func(call context.Context) (*aiv1.KnowledgeDocumentDetail, error) {
		return s.aiEngine.SaveKnowledgeDocument(call, &aiv1.SaveKnowledgeDocumentRequest{
			Key: key, Content: req.Content, Title: strings.TrimSpace(req.Title), Product: strings.TrimSpace(req.Product),
			ExpectedEtag: strings.TrimSpace(req.Etag),
		})
	})
	if err != nil {
		return nil, err
	}
	return toDocumentResponse(saved), nil
}

// GetRefreshStatus 查询当前知识库同步与向量化刷新进度。
func (s *Service) GetRefreshStatus(ctx context.Context) (*RefreshResponse, error) {
	if s.aiEngine == nil {
		return &RefreshResponse{
			Available: false,
			Phase:     "IDLE",
			Message:   "AI 知识引擎未配置",
		}, nil
	}
	st, err := s.aiEngine.GetKnowledgeRefreshStatus(ctx)
	if err != nil {
		return &RefreshResponse{
			Available: false,
			Phase:     "IDLE",
			Message:   "AI 知识引擎暂不可达",
		}, nil
	}
	return toRefreshResponse(st, ""), nil
}

func (s *Service) TriggerFullRefresh(ctx context.Context) (*RefreshResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.IllegalParam("AI 知识引擎未启用，无法刷新索引")
	}
	return s.refresh(ctx, "", true, "提交全量知识库同步失败")
}

func (s *Service) TriggerDocumentRefresh(ctx context.Context, key string) (*RefreshResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.IllegalParam("AI 知识引擎未启用，无法刷新文档索引")
	}
	key, err := documentKey(key)
	if err != nil {
		return nil, err
	}
	return s.refresh(ctx, key, false, "提交单文档索引同步失败")
}

// 锁保护刷新任务提交，PGVector 替换旧切片和清理已删除文档由 AI 引擎异步完成。
func (s *Service) refresh(ctx context.Context, key string, full bool, failure string) (*RefreshResponse, error) {
	st, err := withWriteLease(ctx, s, failure, func(call context.Context) (*aiv1.KnowledgeRefreshStatus, error) {
		return s.aiEngine.TriggerKnowledgeRefresh(call, key, full)
	})
	if err != nil {
		return nil, err
	}
	return toRefreshResponse(st, key), nil
}

func matchesAllTerms(it *aiv1.KnowledgeDocumentSummary, terms []string) bool {
	haystack := strings.ToLower(it.GetKey() + " " + it.GetTitle() + " " + it.GetProduct() + " " + it.GetDocId())
	for _, t := range terms {
		if !strings.Contains(haystack, t) {
			return false
		}
	}
	return true
}

func mapGRPCError(err error, fallback string) error {
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.InvalidArgument, codes.NotFound, codes.AlreadyExists, codes.FailedPrecondition, codes.Aborted:
			msg := strings.TrimSpace(st.Message())
			if msg == "" {
				msg = fallback
			}
			return errcode.IllegalParam(msg)
		case codes.PermissionDenied:
			return errcode.Forbidden(st.Message())
		}
	}
	return errcode.Internal(fallback)
}
