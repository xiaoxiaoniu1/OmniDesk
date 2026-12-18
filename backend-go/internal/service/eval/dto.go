package eval

import "time"

const (
	RunLockKey         = "rag:eval:run:lock"
	RunCancelKeyPrefix = "rag:eval:run:cancel:"

	MetricFaithfulness       = "faithfulness"
	MetricResponseRelevancy  = "response_relevancy"
	MetricContextPrecision   = "context_precision"
	MetricContextRecall      = "context_recall"
	MetricFactualCorrectness = "factual_correctness"

	RunTypeOffline = "OFFLINE_DATASET"
	RunTypeOnline  = "ONLINE_SAMPLE"

	ChannelFAQDirect    = "FAQ_DIRECT"
	ChannelRAGDoc       = "RAG_DOC"
	ChannelRAGFAQBridge = "RAG_FAQ_BRIDGE"
	ChannelAgentDirect  = "AGENT_DIRECT"
	ChannelHandoffCard  = "HANDOFF_CARD"
	ChannelWorkOrder    = "WORK_ORDER"
	ChannelNoEvidence   = "NO_EVIDENCE"
	ChannelError        = "ERROR"

	StatusQueued        = "QUEUED"
	StatusGenerating    = "GENERATING"
	StatusScoring       = "SCORING"
	StatusSucceeded     = "SUCCEEDED"
	StatusPartialFailed = "PARTIAL_FAILED"
	StatusFailed        = "FAILED"
	StatusCancelled     = "CANCELLED"

	DefaultDatasetName = "核心客服回归基准集"
)

var (
	AllMetrics = []string{
		MetricFaithfulness,
		MetricResponseRelevancy,
		MetricContextPrecision,
		MetricContextRecall,
		MetricFactualCorrectness,
	}

	OnlineDefaultMetrics = []string{
		MetricFaithfulness,
		MetricResponseRelevancy,
	}

	validExpectedChannels = map[string]struct{}{
		"ANY":    {},
		"FAQ":    {},
		"RAG":    {},
		"REJECT": {},
	}

	validExpectedBehaviors = map[string]struct{}{
		"ANSWER":       {},
		"NO_ANSWER":    {},
		"OUT_OF_SCOPE": {},
	}

	validChannelModes = map[string]struct{}{
		"DUAL_CHANNEL": {},
		"RAG_ONLY":     {},
	}

	validReviewStatuses = map[string]struct{}{
		"PENDING":            {},
		"MANUAL":             {},
		"CONFIRMED":          {},
		"FALSE_POSITIVE":     {},
		"FIXED":              {},
		"GENERATION_FAILURE": {},
	}
)

func IsRunningStatus(st string) bool {
	return st == StatusQueued || st == StatusGenerating || st == StatusScoring
}

func IsCompletedStatus(st string) bool {
	return st == StatusSucceeded || st == StatusPartialFailed
}

// ContextSnippet 描述评测与线上 Trace 保存的单条召回片段快照。
type ContextSnippet struct {
	DocID     string  `json:"docId"`
	Product   string  `json:"product"`
	Title     string  `json:"title"`
	SourceURL string  `json:"sourceUrl"`
	Text      string  `json:"text"`
	Score     float64 `json:"score"`
}

// PageResponse 通用分页响应包装。
type PageResponse[T any] struct {
	Total int64 `json:"total"`
	Page  int   `json:"page"`
	Size  int   `json:"size"`
	Items []T   `json:"items"`
}

// DatasetCreateRequest 对应 POST /api/admin/eval/datasets 请求体。
type DatasetCreateRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// CaseSaveRequest 对应 POST /datasets/:datasetId/cases 与 PUT /cases/:caseId 请求体。
type CaseSaveRequest struct {
	ExternalID       string   `json:"externalId"`
	Question         string   `json:"question"`
	PreviousQuestion string   `json:"previousQuestion"`
	ExpectedChannel  string   `json:"expectedChannel"`
	ExpectedBehavior string   `json:"expectedBehavior"`
	ExpectedFAQID    string   `json:"expectedFaqId"`
	GoldenDocID      string   `json:"goldenDocId"`
	Evidence         []string `json:"evidence"`
	ReferenceAnswer  string   `json:"referenceAnswer"`
	AnswerCheck      string   `json:"answerCheck"`
	Enabled          *bool    `json:"enabled"`
}

// ImportJSONLRequest 对应 POST /datasets/:datasetId/import 请求体。
type ImportJSONLRequest struct {
	CasesJSONL      string `json:"casesJsonl"`
	ReferencesJSONL string `json:"referencesJsonl"`
}

// StartRunRequest 对应 POST /api/admin/eval/runs 离线评测请求体。
type StartRunRequest struct {
	DatasetID        string   `json:"datasetId"`
	Name             string   `json:"name"`
	ChannelMode      string   `json:"channelMode"`
	IncludeFAQBridge *bool    `json:"includeFaqBridge"`
	Metrics          []string `json:"metrics"`
	Limit            *int     `json:"limit"`
}

// OnlineSampleRequest 对应 POST /api/admin/eval/runs/online-sample 请求体。
type OnlineSampleRequest struct {
	Name         string   `json:"name"`
	TraceIDs     []string `json:"traceIds"`
	Channel      string   `json:"channel"`
	Feedback     string   `json:"feedback"`
	AnswerStatus string   `json:"answerStatus"`
	FAQBridged   *bool    `json:"faqBridged"`
	StartTime    string   `json:"startTime"`
	EndTime      string   `json:"endTime"`
	SampleSize   *int     `json:"sampleSize"`
	Metrics      []string `json:"metrics"`
}

// ReviewRequest 对应 POST /api/admin/eval/results/:resultId/review 请求体。
type ReviewRequest struct {
	ReviewStatus string `json:"reviewStatus"`
	ReviewNote   string `json:"reviewNote"`
}

// PromoteTraceRequest 对应 POST /api/admin/eval/traces/:traceId/promote 请求体。
type PromoteTraceRequest struct {
	DatasetID        string `json:"datasetId"`
	ExpectedChannel  string `json:"expectedChannel"`
	ExpectedBehavior string `json:"expectedBehavior"`
	ReferenceAnswer  string `json:"referenceAnswer"`
	AnswerCheck      string `json:"answerCheck"`
}

// HealthResponse 对应 GET /api/admin/eval/health 响应 DTO。
type HealthResponse struct {
	Reachable          bool     `json:"reachable"`
	JudgeConfigured    bool     `json:"judgeConfigured"`
	JudgeModel         string   `json:"judgeModel"`
	JudgeBaseURL       string   `json:"judgeBaseUrl"`
	JudgeMode          string   `json:"judgeMode"`
	DisableThinking    bool     `json:"disableThinking"`
	EmbeddingURL       string   `json:"embeddingUrl"`
	EmbeddingModel     string   `json:"embeddingModel"`
	EmbeddingReachable bool     `json:"embeddingReachable"`
	RagasVersion       string   `json:"ragasVersion"`
	JudgeFingerprint   string   `json:"judgeFingerprint"`
	SupportedMetrics   []string `json:"supportedMetrics"`
	Message            string   `json:"message"`
}

// DatasetResponse 对应评测数据集响应 DTO。
type DatasetResponse struct {
	DatasetID   string    `json:"datasetId"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CaseCount   int       `json:"caseCount"`
	CreatedBy   string    `json:"createdBy"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// CaseResponse 对应评测用例响应 DTO。
type CaseResponse struct {
	CaseID           string    `json:"caseId"`
	DatasetID        string    `json:"datasetId"`
	ExternalID       string    `json:"externalId"`
	Question         string    `json:"question"`
	PreviousQuestion string    `json:"previousQuestion"`
	ExpectedChannel  string    `json:"expectedChannel"`
	ExpectedBehavior string    `json:"expectedBehavior"`
	ExpectedFAQID    string    `json:"expectedFaqId"`
	GoldenDocID      string    `json:"goldenDocId"`
	Evidence         []string  `json:"evidence"`
	ReferenceAnswer  string    `json:"referenceAnswer"`
	AnswerCheck      string    `json:"answerCheck"`
	Enabled          bool      `json:"enabled"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// ImportResponse 对应 JSONL 导入汇总响应 DTO。
type ImportResponse struct {
	Created    int      `json:"created"`
	Updated    int      `json:"updated"`
	Skipped    int      `json:"skipped"`
	TotalCount int      `json:"totalCount"`
	Errors     []string `json:"errors"`
}

// RunResponse 对应评测批次响应 DTO。
type RunResponse struct {
	RunID            string         `json:"runId"`
	Name             string         `json:"name"`
	RunType          string         `json:"runType"`
	ChannelMode      string         `json:"channelMode"`
	IncludeFAQBridge bool           `json:"includeFaqBridge"`
	DatasetID        *string        `json:"datasetId"`
	Status           string         `json:"status"`
	TotalCases       int            `json:"totalCases"`
	GeneratedCases   int            `json:"generatedCases"`
	ScoredCases      int            `json:"scoredCases"`
	FailedCases      int            `json:"failedCases"`
	Metrics          []string       `json:"metrics"`
	ConfigSnapshot   map[string]any `json:"configSnapshot"`
	JudgeConfig      map[string]any `json:"judgeConfig"`
	Summary          map[string]any `json:"summary"`
	ErrorMessage     string         `json:"errorMessage"`
	CreatedBy        string         `json:"createdBy"`
	StartedAt        *time.Time     `json:"startedAt"`
	FinishedAt       *time.Time     `json:"finishedAt"`
	CreatedAt        time.Time      `json:"createdAt"`
}

// ResultResponse 对应逐题评测明细与白盒诊断响应 DTO。
type ResultResponse struct {
	ResultID             string           `json:"resultId"`
	RunID                string           `json:"runId"`
	CaseID               *string          `json:"caseId"`
	ExternalID           string           `json:"externalId"`
	TraceID              *string          `json:"traceId"`
	UserInput            string           `json:"userInput"`
	PreviousQuestion     string           `json:"previousQuestion"`
	RewrittenQueries     []string         `json:"rewrittenQueries"`
	Intent               string           `json:"intent"`
	RetrievalStrategy    string           `json:"retrievalStrategy"`
	AgentTrace           []map[string]any `json:"agentTrace"`
	ExpectedChannel      string           `json:"expectedChannel"`
	ActualChannel        string           `json:"actualChannel"`
	RoutingMatched       *bool            `json:"routingMatched"`
	ExpectedBehavior     string           `json:"expectedBehavior"`
	MatchedFAQID         *string          `json:"matchedFaqId"`
	FAQBridged           bool             `json:"faqBridged"`
	AnswerStatus         string           `json:"answerStatus"`
	AnswerText           string           `json:"answerText"`
	ReferenceAnswer      string           `json:"referenceAnswer"`
	RetrievedContexts    []ContextSnippet `json:"retrievedContexts"`
	UsedSourceIDs        []string         `json:"usedSourceIds"`
	RerankStatus         string           `json:"rerankStatus"`
	ElapsedMs            int64            `json:"elapsedMs"`
	RerankMs             int64            `json:"rerankMs"`
	SourceEvidencePassed *bool            `json:"sourceEvidencePassed"`
	MissingEvidence      []string         `json:"missingEvidence"`
	Faithfulness         *float64         `json:"faithfulness"`
	ResponseRelevancy    *float64         `json:"responseRelevancy"`
	ContextPrecision     *float64         `json:"contextPrecision"`
	ContextRecall        *float64         `json:"contextRecall"`
	FactualCorrectness   *float64         `json:"factualCorrectness"`
	MetricDetails        map[string]any   `json:"metricDetails"`
	Errors               map[string]any   `json:"errors"`
	ReviewStatus         string           `json:"reviewStatus"`
	ReviewNote           string           `json:"reviewNote"`
	CreatedAt            time.Time        `json:"createdAt"`
}

// TraceResponse 对应线上真实问答 Trace 快照响应 DTO。
type TraceResponse struct {
	TraceID           string           `json:"traceId"`
	ConversationID    string           `json:"conversationId"`
	SessionID         string           `json:"sessionId"`
	UserMessageID     *string          `json:"userMessageId"`
	AIMessageID       *string          `json:"aiMessageId"`
	Channel           string           `json:"channel"`
	MatchedFAQID      *string          `json:"matchedFaqId"`
	FAQMatchType      string           `json:"faqMatchType"`
	FAQBridged        bool             `json:"faqBridged"`
	UserQuestion      string           `json:"userQuestion"`
	RewrittenQueries  []string         `json:"rewrittenQueries"`
	Intent            string           `json:"intent"`
	RetrievalStrategy string           `json:"retrievalStrategy"`
	AgentTrace        []map[string]any `json:"agentTrace"`
	RetrievedContexts []ContextSnippet `json:"retrievedContexts"`
	UsedSourceIDs     []string         `json:"usedSourceIds"`
	AnswerText        string           `json:"answerText"`
	AnswerStatus      string           `json:"answerStatus"`
	RerankStatus      string           `json:"rerankStatus"`
	PromptRevisions   map[string]any   `json:"promptRevisions"`
	IndexSignature    string           `json:"indexSignature"`
	ElapsedMs         int64            `json:"elapsedMs"`
	RerankMs          int64            `json:"rerankMs"`
	Feedback          string           `json:"feedback"`
	CreatedAt         time.Time        `json:"createdAt"`
}

// OverviewResponse 对应 GET /api/admin/eval/overview 响应 DTO。
type OverviewResponse struct {
	LatestRun                  *RunResponse     `json:"latestRun"`
	RunningCount               int              `json:"runningCount"`
	DatasetCount               int              `json:"datasetCount"`
	Trends                     []map[string]any `json:"trends"`
	OnlineChannelDistribution  []map[string]any `json:"onlineChannelDistribution"`
	OnlineFeedbackDistribution []map[string]any `json:"onlineFeedbackDistribution"`
}

// CompareResponse 对应 GET /api/admin/eval/runs/compare 双版本对比响应 DTO。
type CompareResponse struct {
	BeforeRunID    string             `json:"beforeRunId"`
	BeforeRunName  string             `json:"beforeRunName"`
	AfterRunID     string             `json:"afterRunId"`
	AfterRunName   string             `json:"afterRunName"`
	MatchedCases   int                `json:"matchedCases"`
	ImprovedCases  int                `json:"improvedCases"`
	RegressedCases int                `json:"regressedCases"`
	UnchangedCases int                `json:"unchangedCases"`
	BeforeSummary  map[string]any     `json:"beforeSummary"`
	AfterSummary   map[string]any     `json:"afterSummary"`
	MetricDelta    map[string]float64 `json:"metricDelta"`
	Changes        []map[string]any   `json:"changes"`
}
