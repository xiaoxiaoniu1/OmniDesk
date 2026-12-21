package faq

import (
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
)

// AdminFAQQuery 对应 GET /api/admin/faq/items 分页筛选入参。
type AdminFAQQuery struct {
	Product            string
	Status             string
	NeedReview         *bool
	QualityFlag        string
	Keyword            string
	SourceUpdatedStart string
	SourceUpdatedEnd   string
	Page               int
	Size               int
}

// AdminFAQSaveRequest 对应 POST /api/admin/faq/items 与 PUT /api/admin/faq/items/:faqId 请求体。
type AdminFAQSaveRequest struct {
	FAQID         string   `json:"faqId"`
	Product       string   `json:"product"`
	Module        string   `json:"module"`
	Question      string   `json:"question"`
	AnswerShort   string   `json:"answerShort"`
	AnswerDetail  string   `json:"answerDetail"`
	Keywords      string   `json:"keywords"`
	SourceURL     string   `json:"sourceUrl"`
	SourceArticle string   `json:"sourceArticle"`
	SourceVersion string   `json:"sourceVersion"`
	QualityFlags  *string  `json:"qualityFlags"`
	Priority      *int     `json:"priority"`
	Status        string   `json:"status"`
	NeedReview    *bool    `json:"needReview"`
	Variants      []string `json:"variants"`
}

// AdminFAQStatusRequest 对应 POST /api/admin/faq/items/:faqId/status 请求体。
type AdminFAQStatusRequest struct {
	Status string `json:"status"`
}

// AdminBatchReviewRequest 对应 POST /api/admin/faq/items/batch-review 请求体。
type AdminBatchReviewRequest struct {
	FAQIDs []string `json:"faqIds"`
	Status string   `json:"status"`
}

// AdminQueryLogFilter 对应 GET /api/admin/faq/query-logs 筛选入参。
type AdminQueryLogFilter struct {
	CustomerID  string
	MatchType   string
	RawQuestion string
	FAQKeyword  string
	StartTime   string
	EndTime     string
	Page        int
	Size        int
}

// AdminFeedbackFilter 对应 GET /api/admin/faq/feedback 筛选入参。
type AdminFeedbackFilter struct {
	Product    string
	Helpful    *bool
	CustomerID string
	FAQKeyword string
	StartTime  string
	EndTime    string
	Page       int
	Size       int
}

// VariantResponse 对应后台 FAQ 详情中的同义问项。
type VariantResponse struct {
	VariantID    string `json:"variantId"`
	Question     string `json:"question"`
	QuestionNorm string `json:"questionNorm"`
	VariantType  string `json:"variantType"`
	Weight       int    `json:"weight"`
	Status       string `json:"status"`
}

// ItemResponse 对应后台 FAQ 列表与详情响应 DTO。
type ItemResponse struct {
	FAQID           string            `json:"faqId"`
	Source          string            `json:"source"`
	SourceFAQID     *string           `json:"sourceFaqId"`
	Product         string            `json:"product"`
	Module          string            `json:"module"`
	Question        string            `json:"question"`
	QuestionNorm    string            `json:"questionNorm"`
	AnswerShort     string            `json:"answerShort"`
	AnswerDetail    string            `json:"answerDetail"`
	Keywords        string            `json:"keywords"`
	SourceURL       string            `json:"sourceUrl"`
	SourceArticle   string            `json:"sourceArticle"`
	SourceArticleID string            `json:"sourceArticleId"`
	SourceUpdatedAt *time.Time        `json:"sourceUpdatedAt"`
	SourceVersion   string            `json:"sourceVersion"`
	QualityFlags    string            `json:"qualityFlags"`
	Priority        int               `json:"priority"`
	Status          string            `json:"status"`
	NeedReview      bool              `json:"needReview"`
	CreatedAt       time.Time         `json:"createdAt"`
	UpdatedAt       time.Time         `json:"updatedAt"`
	Variants        []VariantResponse `json:"variants"`
}

// PageResponse 对应后台 FAQ 分页响应 DTO。
type PageResponse struct {
	Total int64          `json:"total"`
	Page  int            `json:"page"`
	Size  int            `json:"size"`
	Items []ItemResponse `json:"items"`
}

// ImportPreviewResponse 对应 CSV 导入预览与导入结果响应 DTO。
type ImportPreviewResponse struct {
	Total    int            `json:"total"`
	Valid    int            `json:"valid"`
	Invalid  int            `json:"invalid"`
	Imported int            `json:"imported"`
	Errors   []string       `json:"errors"`
	Samples  []ItemResponse `json:"samples"`
}

// IndexRebuildResponse 对应强制重建 FAQ 内存索引响应 DTO。
type IndexRebuildResponse struct {
	Version  int64 `json:"version"`
	DocCount int   `json:"docCount"`
}

// QueryLogResponse 对应后台 FAQ 查询日志单行响应 DTO。
type QueryLogResponse struct {
	QueryID         string    `json:"queryId"`
	ConversationID  string    `json:"conversationId"`
	CustomerID      string    `json:"customerId"`
	RawQuestion     string    `json:"rawQuestion"`
	MatchedFAQID    *string   `json:"matchedFaqId"`
	MatchedQuestion *string   `json:"matchedQuestion"`
	MatchType       string    `json:"matchType"`
	LatencyMs       int       `json:"latencyMs"`
	CreatedAt       time.Time `json:"createdAt"`
}

// QueryLogPageResponse 对应后台 FAQ 查询日志分页响应 DTO。
type QueryLogPageResponse struct {
	Total int64              `json:"total"`
	Page  int                `json:"page"`
	Size  int                `json:"size"`
	Items []QueryLogResponse `json:"items"`
}

// FeedbackResponse 对应后台 FAQ 用户反馈单行响应 DTO。
type FeedbackResponse struct {
	FeedbackID  string    `json:"feedbackId"`
	FAQID       string    `json:"faqId"`
	FAQQuestion string    `json:"faqQuestion"`
	Product     string    `json:"product"`
	CustomerID  string    `json:"customerId"`
	Helpful     bool      `json:"helpful"`
	CreatedAt   time.Time `json:"createdAt"`
}

// FeedbackPageResponse 对应后台 FAQ 用户反馈分页响应 DTO。
type FeedbackPageResponse struct {
	Total int64              `json:"total"`
	Page  int                `json:"page"`
	Size  int                `json:"size"`
	Items []FeedbackResponse `json:"items"`
}

func toItemResponse(row model.FAQItem, variants []model.FAQVariant) ItemResponse {
	vList := make([]VariantResponse, 0, len(variants))
	for _, v := range variants {
		vList = append(vList, VariantResponse{
			VariantID:    v.VariantID,
			Question:     v.Question,
			QuestionNorm: v.QuestionNorm,
			VariantType:  v.VariantType,
			Weight:       v.Weight,
			Status:       v.Status,
		})
	}
	return ItemResponse{
		FAQID:           row.FAQID,
		Source:          row.Source,
		SourceFAQID:     row.SourceFAQID,
		Product:         row.Product,
		Module:          row.Module,
		Question:        row.Question,
		QuestionNorm:    row.QuestionNorm,
		AnswerShort:     row.AnswerShort,
		AnswerDetail:    row.AnswerDetail,
		Keywords:        row.Keywords,
		SourceURL:       row.SourceURL,
		SourceArticle:   row.SourceArticle,
		SourceArticleID: row.SourceArticleID,
		SourceUpdatedAt: row.SourceUpdatedAt,
		SourceVersion:   row.SourceVersion,
		QualityFlags:    row.QualityFlags,
		Priority:        row.Priority,
		Status:          row.Status,
		NeedReview:      row.NeedReview,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
		Variants:        vList,
	}
}
