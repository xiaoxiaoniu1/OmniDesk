package knowledge

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxDocBytes           = 2 * 1024 * 1024
	maxKeyLen             = 2048
	maxKeywordLen         = 200
	knowledgeWriteLockKey = "knowledge:documents:write"
	knowledgeWriteLease   = 30 * time.Second
)

// SaveDocumentRequest 对应 PUT /api/admin/rag/document 请求体。
type SaveDocumentRequest struct {
	Key     string `json:"key"`
	Etag    string `json:"etag"`
	Content string `json:"content"`
	Title   string `json:"title"`
	Product string `json:"product"`
}

// RefreshDocumentRequest 对应 POST /api/admin/rag/document/refresh 请求体。
type RefreshDocumentRequest struct {
	Key string `json:"key"`
}

// PageItem 对应知识库列表单行响应 DTO。
type PageItem struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
	Etag string `json:"etag"`
}

// PageResponse 对应 GET /api/admin/rag/documents 响应 DTO。
type PageResponse struct {
	Items      []PageItem `json:"items"`
	NextMarker *string    `json:"nextMarker"`
}

// DocumentResponse 对应 GET/PUT /api/admin/rag/document 响应 DTO。
type DocumentResponse struct {
	Key            string  `json:"key"`
	Etag           string  `json:"etag"`
	Size           int64   `json:"size"`
	Title          string  `json:"title"`
	Product        string  `json:"product"`
	DocID          string  `json:"docId"`
	SourceURL      string  `json:"sourceUrl"`
	IngestStatus   string  `json:"ingestStatus"`
	Metadata       string  `json:"metadata"`
	Content        string  `json:"content"`
	Editable       bool    `json:"editable"`
	ReadOnlyReason *string `json:"readOnlyReason"`
}

// RefreshResponse 对应 GET/POST /api/admin/rag/refresh 与 /document/refresh 响应 DTO。
type RefreshResponse struct {
	Available   bool    `json:"available"`
	Phase       string  `json:"phase"`
	Message     string  `json:"message"`
	StartedAt   *string `json:"startedAt"`
	FinishedAt  *string `json:"finishedAt"`
	Documents   int     `json:"documents"`
	Chunks      int     `json:"chunks"`
	DocumentKey *string `json:"documentKey"`
}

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

func (s *Service) acquireWriteLease(ctx context.Context) (*redislock.Lease, error) {
	if s.locks == nil {
		return nil, nil
	}
	lease, err := s.locks.Acquire(ctx, knowledgeWriteLockKey, redislock.NewOwner(), redislock.Options{
		Lease:    knowledgeWriteLease,
		Watchdog: true,
	})
	if errors.Is(err, redislock.ErrNotAcquired) {
		return nil, errcode.IllegalParam("正在保存文档或刷新索引，请稍后重试")
	}
	if err != nil {
		return nil, errcode.Internal("知识库分布式写锁暂不可用，请检查 Redis 连接")
	}
	return lease, nil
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
	if len([]rune(kw)) > maxKeywordLen {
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
		etag := it.GetEtag()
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
	if nm := strings.TrimSpace(resp.GetNextMarker()); nm != "" && resp.GetHasMore() {
		nextMarker = &nm
	} else if nm != "" && len(terms) == 0 {
		nextMarker = &nm
	}
	return &PageResponse{
		Items:      items,
		NextMarker: nextMarker,
	}, nil
}

// GetDocument 读取单篇云端知识文档正文与元数据。
func (s *Service) GetDocument(ctx context.Context, key string) (*DocumentResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.Internal("AI 引擎尚未连接")
	}
	trimmedKey := strings.TrimSpace(key)
	if trimmedKey == "" || len(trimmedKey) > maxKeyLen {
		return nil, errcode.IllegalParam("知识文档路径无效")
	}

	doc, err := s.aiEngine.GetKnowledgeDocument(ctx, trimmedKey)
	if err != nil {
		return nil, mapGRPCError(err, "知识文档读取失败")
	}
	return toDocumentResponse(doc), nil
}

// SaveDocument 保存编辑后的知识文档正文。
func (s *Service) SaveDocument(ctx context.Context, req SaveDocumentRequest) (*DocumentResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.Internal("AI 引擎尚未连接")
	}
	trimmedKey := strings.TrimSpace(req.Key)
	if trimmedKey == "" || len(trimmedKey) > maxKeyLen {
		return nil, errcode.IllegalParam("知识文档路径无效")
	}
	if strings.TrimSpace(req.Content) == "" || len(req.Content) > maxDocBytes {
		return nil, errcode.IllegalParam("正文不能为空，且 UTF-8 文档不能超过 2 MiB")
	}
	if len(req.Etag) > 256 {
		return nil, errcode.IllegalParam("文档版本标识过长")
	}

	lease, err := s.acquireWriteLease(ctx)
	if err != nil {
		return nil, err
	}
	if lease != nil {
		defer func() {
			_ = lease.Release(context.Background())
		}()
	}

	saved, err := s.aiEngine.SaveKnowledgeDocument(ctx, &aiv1.SaveKnowledgeDocumentRequest{
		Key:          trimmedKey,
		Content:      req.Content,
		Title:        strings.TrimSpace(req.Title),
		Product:      strings.TrimSpace(req.Product),
		ExpectedEtag: strings.TrimSpace(req.Etag),
	})
	if err != nil {
		return nil, mapGRPCError(err, "知识文档保存失败")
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

// TriggerFullRefresh 触发异步全量/增量知识库索引刷新（与文档保存共用分布式写锁互斥）。
func (s *Service) TriggerFullRefresh(ctx context.Context) (*RefreshResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.IllegalParam("AI 知识引擎未启用，无法刷新索引")
	}
	lease, err := s.acquireWriteLease(ctx)
	if err != nil {
		return nil, err
	}
	if lease != nil {
		defer func() {
			_ = lease.Release(context.Background())
		}()
	}
	st, err := s.aiEngine.TriggerKnowledgeRefresh(ctx, "", true)
	if err != nil {
		return nil, mapGRPCError(err, "提交全量知识库同步失败")
	}
	return toRefreshResponse(st, ""), nil
}

// TriggerDocumentRefresh 触发单篇知识文档增量重切分与向量更新（与文档保存共用分布式写锁互斥）。
func (s *Service) TriggerDocumentRefresh(ctx context.Context, key string) (*RefreshResponse, error) {
	if s.aiEngine == nil {
		return nil, errcode.IllegalParam("AI 知识引擎未启用，无法刷新文档索引")
	}
	trimmedKey := strings.TrimSpace(key)
	if trimmedKey == "" || len(trimmedKey) > maxKeyLen {
		return nil, errcode.IllegalParam("知识文档路径无效")
	}
	lease, err := s.acquireWriteLease(ctx)
	if err != nil {
		return nil, err
	}
	if lease != nil {
		defer func() {
			_ = lease.Release(context.Background())
		}()
	}
	st, err := s.aiEngine.TriggerKnowledgeRefresh(ctx, trimmedKey, false)
	if err != nil {
		return nil, mapGRPCError(err, "提交单文档索引同步失败")
	}
	return toRefreshResponse(st, trimmedKey), nil
}

func toDocumentResponse(doc *aiv1.KnowledgeDocumentDetail) *DocumentResponse {
	if doc == nil {
		return &DocumentResponse{}
	}
	content := doc.GetContent()
	size := doc.GetSize()
	if size <= 0 {
		size = int64(len(content))
	}
	etag := strings.TrimSpace(doc.GetEtag())
	if etag == "" {
		etag = contentEtag(content)
	}
	meta := fmt.Sprintf("doc_id: %s\nproduct: %s\ntitle: %s\nsource_url: %s\nupdated_at: %s",
		doc.GetDocId(), doc.GetProduct(), doc.GetTitle(), doc.GetSourceUrl(), doc.GetUpdatedAt())

	return &DocumentResponse{
		Key:            doc.GetKey(),
		Etag:           etag,
		Size:           size,
		Title:          doc.GetTitle(),
		Product:        doc.GetProduct(),
		DocID:          doc.GetDocId(),
		SourceURL:      doc.GetSourceUrl(),
		IngestStatus:   "READY",
		Metadata:       meta,
		Content:        content,
		Editable:       true,
		ReadOnlyReason: nil,
	}
}

func toRefreshResponse(st *aiv1.KnowledgeRefreshStatus, docKey string) *RefreshResponse {
	if st == nil {
		return &RefreshResponse{
			Available: true,
			Phase:     "IDLE",
			Message:   "尚未执行同步",
		}
	}
	phase := strings.ToUpper(strings.TrimSpace(st.GetStatus()))
	if phase == "" {
		phase = "IDLE"
	}
	msg := strings.TrimSpace(st.GetErrorMessage())
	if msg == "" {
		switch phase {
		case "IDLE":
			msg = "尚未执行同步"
		case "QUEUED", "RUNNING", "SYNCING", "INDEXING":
			msg = "正在同步并更新向量检索索引"
		case "SUCCEEDED":
			msg = "知识库索引同步发布完成"
		case "FAILED":
			msg = "知识库索引同步失败，原检索快照已保留"
		default:
			msg = phase
		}
	}

	docs := int(st.GetProcessedDocs())
	if docs == 0 && st.GetTotalDocs() > 0 {
		docs = int(st.GetTotalDocs())
	}
	chunks := int(st.GetChildChunks())
	if chunks == 0 && st.GetParentChunks() > 0 {
		chunks = int(st.GetParentChunks())
	}

	var startedAt *string
	if s := strings.TrimSpace(st.GetStartedAt()); s != "" {
		startedAt = &s
	}
	var finishedAt *string
	if f := strings.TrimSpace(st.GetFinishedAt()); f != "" {
		finishedAt = &f
	}
	var keyPtr *string
	if strings.TrimSpace(docKey) != "" {
		k := strings.TrimSpace(docKey)
		keyPtr = &k
	}

	return &RefreshResponse{
		Available:   true,
		Phase:       phase,
		Message:     msg,
		StartedAt:   startedAt,
		FinishedAt:  finishedAt,
		Documents:   docs,
		Chunks:      chunks,
		DocumentKey: keyPtr,
	}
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

func contentEtag(content string) string {
	sum := sha1.Sum([]byte(content))
	return hex.EncodeToString(sum[:])
}

func syntheticEtag(key, updatedAt string, size int64) string {
	return contentEtag(fmt.Sprintf("%s|%s|%d", key, updatedAt, size))
}

func mapGRPCError(err error, fallback string) error {
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.InvalidArgument, codes.NotFound, codes.AlreadyExists, codes.FailedPrecondition:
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
