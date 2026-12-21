package knowledge

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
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

	return &RefreshResponse{
		Available:   true,
		Phase:       phase,
		Message:     msg,
		StartedAt:   optional(st.GetStartedAt()),
		FinishedAt:  optional(st.GetFinishedAt()),
		Documents:   docs,
		Chunks:      chunks,
		DocumentKey: optional(docKey),
	}
}

func optional(raw string) *string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil
	}
	return &value
}

// 仅用于旧引擎未返回 ETag 的正文。正常读写必须保留引擎对含元数据原文件计算的版本。
func contentEtag(content string) string {
	const block = 4 << 20
	prefix := byte(0x16)
	digest := sha1.New()
	if len(content) <= block {
		digest.Write([]byte(content))
	} else {
		prefix = 0x96
		for len(content) > 0 {
			n := min(block, len(content))
			sum := sha1.Sum([]byte(content[:n]))
			digest.Write(sum[:])
			content = content[n:]
		}
	}
	return base64.URLEncoding.EncodeToString(digest.Sum([]byte{prefix}))
}

// 旧版列表只有摘要，沿用原显示指纹。编辑时使用详情接口返回的 ETag。
func syntheticEtag(key, updatedAt string, size int64) string {
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%d", key, updatedAt, size)))
	return hex.EncodeToString(sum[:])
}
