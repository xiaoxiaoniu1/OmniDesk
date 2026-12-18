package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ port.EvalTraceRecorder = (*Service)(nil)

// Service 提供线上 RAG Trace 采集、数据集与 JSONL 用例管理、离线/线上抽样异步评测及双版本对比服务。
type Service struct {
	db           *gorm.DB
	rdb          *redis.Client
	cfg          config.EvalConfig
	faqPort      port.FAQPort
	aiEngine     port.AiEnginePort
	promptReader port.PromptReader

	bgCtx    context.Context
	bgCancel context.CancelFunc
	wg       sync.WaitGroup

	cancelMu      sync.Mutex
	cancelledRuns map[string]struct{}
	activeRunMu   sync.Mutex
	activeRunID   string
}

// NewService 构造 RAG 可观测性与评测管理服务。
func NewService(
	db *gorm.DB,
	rdb *redis.Client,
	cfg config.EvalConfig,
	faqPort port.FAQPort,
	aiEngine port.AiEnginePort,
	promptReader port.PromptReader,
) *Service {
	if cfg == (config.EvalConfig{}) {
		cfg.Enabled = true
		cfg.TraceEnabled = true
	}
	if cfg.ScoreTimeoutSecs <= 0 {
		cfg.ScoreTimeoutSecs = 60
	}
	if cfg.ScoreConcurrency <= 0 {
		cfg.ScoreConcurrency = 4
	}
	if cfg.TraceRetentionDays == 0 {
		cfg.TraceRetentionDays = 30
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Service{
		db:            db,
		rdb:           rdb,
		cfg:           cfg,
		faqPort:       faqPort,
		aiEngine:      aiEngine,
		promptReader:  promptReader,
		bgCtx:         bgCtx,
		bgCancel:      bgCancel,
		cancelledRuns: make(map[string]struct{}),
	}
}

// Close 优雅停止后台评测协程并等待在途批次退出。
func (s *Service) Close() {
	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.wg.Wait()
}

// RecordTrace 实现 port.EvalTraceRecorder，记录线上真实问答快照供可观测性与抽样评测使用。
func (s *Service) RecordTrace(ctx context.Context, record port.EvalTraceInput) error {
	if !s.cfg.Enabled || !s.cfg.TraceEnabled {
		return nil
	}
	q := strings.TrimSpace(record.UserQuestion)
	if q == "" {
		return nil
	}

	channel := strings.TrimSpace(record.Channel)
	var rewritten []string
	intent := ""
	strategy := ""
	agentTraceJSON := "[]"
	var contexts []ContextSnippet
	var usedSources []string
	answerStatus := strings.TrimSpace(record.AnswerStatus)
	rerankStatus := "NOT_APPLICABLE"
	indexSig := ""
	elapsedMs := record.ElapsedMs
	var rerankMs int64
	faqBridged := record.FAQBridged

	if pt := record.ProtoTrace; pt != nil {
		if channel == "" && pt.GetChannel() != "" {
			channel = pt.GetChannel()
		}
		rewritten = pt.GetRewrittenQueries()
		intent = pt.GetIntent()
		strategy = pt.GetRetrievalStrategy()
		if strings.TrimSpace(pt.GetAgentTraceJson()) != "" {
			agentTraceJSON = pt.GetAgentTraceJson()
		}
		contexts = parseContextSnippets(pt.GetRetrievedContextsJson(), nil)
		usedSources = pt.GetUsedSourceIds()
		if answerStatus == "" && pt.GetAnswerStatus() != "" {
			answerStatus = pt.GetAnswerStatus()
		}
		if pt.GetRerankStatus() != "" {
			rerankStatus = pt.GetRerankStatus()
		}
		indexSig = pt.GetIndexSignature()
		if elapsedMs <= 0 && pt.GetElapsedMs() > 0 {
			elapsedMs = pt.GetElapsedMs()
		}
		rerankMs = pt.GetRerankMs()
		if pt.GetFaqBridged() {
			faqBridged = true
		}
	}
	if channel == "" {
		channel = ChannelRAGDoc
	}
	if answerStatus == "" {
		answerStatus = "GENERATED"
	}
	if elapsedMs < 0 {
		elapsedMs = 0
	}
	if rerankMs < 0 {
		rerankMs = 0
	}

	rewrittenBytes, _ := json.Marshal(nonNilSlice(rewritten))
	contextsBytes, _ := json.Marshal(nonNilSlice(contexts))
	usedBytes, _ := json.Marshal(nonNilSlice(usedSources))
	revMap := record.PromptRevisions
	if revMap == nil {
		revMap = map[string]string{}
	}
	revBytes, _ := json.Marshal(revMap)

	row := model.RagEvalTrace{
		TraceID:               ids.NewID(),
		ConversationID:        clipEvalStr(record.ConversationID, 32),
		SessionID:             clipEvalStr(record.SessionID, 32),
		UserMessageID:         optionalStringPtr(record.UserMessageID, 32),
		AIMessageID:           optionalStringPtr(record.AIMessageID, 32),
		Channel:               clipEvalStr(channel, 32),
		MatchedFAQID:          optionalStringPtr(record.MatchedFAQID, 32),
		FAQMatchType:          clipEvalStr(record.FAQMatchType, 32),
		FAQBridged:            faqBridged,
		UserQuestion:          clipEvalStr(q, 2000),
		RewrittenQueriesJSON:  string(rewrittenBytes),
		Intent:                clipEvalStr(intent, 32),
		RetrievalStrategy:     clipEvalStr(strategy, 32),
		AgentTraceJSON:        agentTraceJSON,
		RetrievedContextsJSON: string(contextsBytes),
		UsedSourceIDsJSON:     string(usedBytes),
		AnswerText:            record.AnswerText,
		AnswerStatus:          clipEvalStr(answerStatus, 32),
		RerankStatus:          clipEvalStr(rerankStatus, 32),
		PromptRevisionsJSON:   clipEvalStr(string(revBytes), 512),
		IndexSignature:        clipEvalStr(indexSig, 128),
		ElapsedMs:             elapsedMs,
		RerankMs:              rerankMs,
		Feedback:              "",
		CreatedAt:             time.Now(),
	}
	return s.db.WithContext(ctx).Create(&row).Error
}

// UpdateFeedbackByAIMessage 实现 port.EvalTraceRecorder，关联客户对 AI 消息的 UP/DOWN 评价。
func (s *Service) UpdateFeedbackByAIMessage(ctx context.Context, aiMessageID, feedback string) error {
	if !s.cfg.Enabled || !s.cfg.TraceEnabled {
		return nil
	}
	msgID := strings.TrimSpace(aiMessageID)
	fb := strings.ToUpper(strings.TrimSpace(feedback))
	if msgID == "" || (fb != "UP" && fb != "DOWN") {
		return nil
	}
	return s.db.WithContext(ctx).Model(&model.RagEvalTrace{}).
		Where("ai_message_id = ?", msgID).
		Update("feedback", fb).Error
}

// Health 查询 Python RAGAS 裁判引擎健康状态与裁判模型指纹。
func (s *Service) Health(ctx context.Context) (*HealthResponse, error) {
	if s.aiEngine == nil {
		return &HealthResponse{
			Reachable:        false,
			SupportedMetrics: AllMetrics,
			Message:          "AI 裁判引擎尚未连接",
		}, nil
	}
	resp, err := s.aiEngine.Health(ctx)
	if err != nil || resp == nil {
		return &HealthResponse{
			Reachable:        false,
			SupportedMetrics: AllMetrics,
			Message:          "AI 裁判引擎暂不可达",
		}, nil
	}
	details := resp.GetDetails()
	embReachable := resp.GetEmbeddingModel() != ""
	if v, ok := details["embedding_reachable"]; ok {
		embReachable = strings.EqualFold(v, "true") || v == "1"
	}
	disableThinking := true
	if v, ok := details["disable_thinking"]; ok {
		disableThinking = strings.EqualFold(v, "true") || v == "1"
	}
	ragasVer := details["ragas_version"]
	if ragasVer == "" {
		ragasVer = "0.2"
	}
	msg := details["message"]
	if msg == "" {
		msg = resp.GetStatus()
	}
	return &HealthResponse{
		Reachable:          resp.GetOk(),
		JudgeConfigured:    resp.GetJudgeModel() != "",
		JudgeModel:         resp.GetJudgeModel(),
		JudgeBaseURL:       details["judge_base_url"],
		JudgeMode:          nonEmptyStr(details["judge_mode"], "openai_compatible"),
		DisableThinking:    disableThinking,
		EmbeddingURL:       details["embedding_url"],
		EmbeddingModel:     resp.GetEmbeddingModel(),
		EmbeddingReachable: embReachable,
		RagasVersion:       ragasVer,
		JudgeFingerprint:   resp.GetJudgeFingerprint(),
		SupportedMetrics:   AllMetrics,
		Message:            msg,
	}, nil
}

// Overview 返回评测批次趋势、最新成功批次及近 7 天线上问答通道与反馈分布。
func (s *Service) Overview(ctx context.Context, trendLimit int) (*OverviewResponse, error) {
	safeLimit := trendLimit
	if safeLimit < 1 {
		safeLimit = 12
	} else if safeLimit > 30 {
		safeLimit = 30
	}

	var recentSucceeded []model.RagEvalRun
	if err := s.db.WithContext(ctx).
		Where("status = ?", StatusSucceeded).
		Order("created_at DESC, id DESC").
		Limit(safeLimit).
		Find(&recentSucceeded).Error; err != nil {
		return nil, err
	}

	var latestRun *RunResponse
	if len(recentSucceeded) > 0 {
		dto := toRunResponse(&recentSucceeded[0])
		latestRun = &dto
	}

	trends := make([]map[string]any, 0, len(recentSucceeded))
	for i := len(recentSucceeded) - 1; i >= 0; i-- {
		r := &recentSucceeded[i]
		trends = append(trends, map[string]any{
			"runId":       r.RunID,
			"name":        r.Name,
			"status":      r.Status,
			"runType":     r.RunType,
			"channelMode": r.ChannelMode,
			"createdAt":   r.CreatedAt,
			"summary":     parseJSONObject(r.SummaryJSON),
		})
	}

	var runningCount int64
	if err := s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("status IN ?", []string{StatusQueued, StatusGenerating, StatusScoring}).
		Count(&runningCount).Error; err != nil {
		return nil, err
	}

	var datasetCount int64
	if err := s.db.WithContext(ctx).Model(&model.RagEvalDataset{}).Count(&datasetCount).Error; err != nil {
		return nil, err
	}

	sevenDaysAgo := time.Now().AddDate(0, 0, -7)
	var recentTraces []model.RagEvalTrace
	if err := s.db.WithContext(ctx).
		Select("channel", "feedback").
		Where("created_at >= ?", sevenDaysAgo).
		Find(&recentTraces).Error; err != nil {
		return nil, err
	}

	chCounts := make(map[string]int64)
	var chOrder []string
	fbCounts := make(map[string]int64)
	var fbOrder []string
	for _, tr := range recentTraces {
		ch := nonEmptyStr(tr.Channel, "UNKNOWN")
		if _, exists := chCounts[ch]; !exists {
			chOrder = append(chOrder, ch)
		}
		chCounts[ch]++

		fb := strings.TrimSpace(tr.Feedback)
		if fb == "" {
			fb = "NONE"
		}
		if _, exists := fbCounts[fb]; !exists {
			fbOrder = append(fbOrder, fb)
		}
		fbCounts[fb]++
	}

	channelDist := make([]map[string]any, 0, len(chOrder))
	for _, ch := range chOrder {
		channelDist = append(channelDist, map[string]any{"name": ch, "cnt": chCounts[ch]})
	}
	feedbackDist := make([]map[string]any, 0, len(fbOrder))
	for _, fb := range fbOrder {
		feedbackDist = append(feedbackDist, map[string]any{"name": fb, "cnt": fbCounts[fb]})
	}

	return &OverviewResponse{
		LatestRun:                  latestRun,
		RunningCount:               int(runningCount),
		DatasetCount:               int(datasetCount),
		Trends:                     trends,
		OnlineChannelDistribution:  channelDist,
		OnlineFeedbackDistribution: feedbackDist,
	}, nil
}

// ListDatasets 查询全部评测数据集。
func (s *Service) ListDatasets(ctx context.Context) ([]DatasetResponse, error) {
	var rows []model.RagEvalDataset
	if err := s.db.WithContext(ctx).Order("updated_at DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]DatasetResponse, 0, len(rows))
	for i := range rows {
		out = append(out, toDatasetResponse(&rows[i]))
	}
	return out, nil
}

// CreateDataset 新建评测数据集。
func (s *Service) CreateDataset(ctx context.Context, name, description, operator string) (*DatasetResponse, error) {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" || utf8.RuneCountInString(trimmedName) > 128 {
		return nil, errcode.IllegalParam("数据集名称不能为空且不超过 128 字")
	}
	trimmedDesc := strings.TrimSpace(description)
	if utf8.RuneCountInString(trimmedDesc) > 512 {
		return nil, errcode.IllegalParam("数据集说明不能超过 512 字")
	}

	var count int64
	if err := s.db.WithContext(ctx).Model(&model.RagEvalDataset{}).Where("name = ?", trimmedName).Count(&count).Error; err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, errcode.IllegalParam("同名评测数据集已存在")
	}

	now := time.Now()
	row := model.RagEvalDataset{
		DatasetID:   ids.NewID(),
		Name:        trimmedName,
		Description: trimmedDesc,
		CaseCount:   0,
		CreatedBy:   strings.TrimSpace(operator),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return nil, errcode.IllegalParam("同名评测数据集已存在")
	}
	dto := toDatasetResponse(&row)
	return &dto, nil
}

// DeleteDataset 删除指定数据集及其全部用例。
func (s *Service) DeleteDataset(ctx context.Context, datasetID string) error {
	ds, err := s.requireDataset(ctx, datasetID)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("dataset_id = ?", ds.DatasetID).Delete(&model.RagEvalCase{}).Error; err != nil {
			return err
		}
		return tx.Where("dataset_id = ?", ds.DatasetID).Delete(&model.RagEvalDataset{}).Error
	})
}

// BootstrapDefaultDataset 从仓库内置 docs/rag-retrieval-cases.jsonl 幂等初始化默认回归基准集。
func (s *Service) BootstrapDefaultDataset(ctx context.Context, operator string) (*DatasetResponse, error) {
	casesPath := resolveDefaultFilePath(s.cfg.DefaultCasesPath, "docs/rag-retrieval-cases.jsonl")
	if casesPath == "" {
		return nil, errcode.IllegalParam("未找到默认测试集文件 docs/rag-retrieval-cases.jsonl")
	}
	casesBytes, err := os.ReadFile(casesPath)
	if err != nil {
		return nil, errcode.Internal("读取默认测试集文件失败")
	}
	referencesText := ""
	refPath := resolveDefaultFilePath("", "docs/rag-eval-references.jsonl")
	if refPath == "" {
		refPath = resolveDefaultFilePath("", "tools/rag-eval/references.jsonl")
	}
	if refPath != "" {
		if refBytes, readErr := os.ReadFile(refPath); readErr == nil {
			referencesText = string(refBytes)
		}
	}

	var ds model.RagEvalDataset
	err = s.db.WithContext(ctx).Where("name = ?", DefaultDatasetName).First(&ds).Error
	var datasetID string
	if errors.Is(err, gorm.ErrRecordNotFound) {
		created, createErr := s.CreateDataset(
			ctx,
			DefaultDatasetName,
			"由 docs/rag-retrieval-cases.jsonl 初始化的飞书客服核心回归题库",
			operator,
		)
		if createErr != nil {
			return nil, createErr
		}
		datasetID = created.DatasetID
	} else if err != nil {
		return nil, err
	} else {
		datasetID = ds.DatasetID
	}

	if _, err := s.ImportJSONL(ctx, datasetID, string(casesBytes), referencesText); err != nil {
		return nil, err
	}
	refreshed, err := s.requireDataset(ctx, datasetID)
	if err != nil {
		return nil, err
	}
	dto := toDatasetResponse(refreshed)
	return &dto, nil
}

// ListCases 分页查询指定数据集下的评测用例。
func (s *Service) ListCases(ctx context.Context, datasetID, keyword, expectedChannel, expectedBehavior string, enabled *bool, page, size int) (*PageResponse[CaseResponse], error) {
	if _, err := s.requireDataset(ctx, datasetID); err != nil {
		return nil, err
	}
	safePage, safeSize, offset := sanitizePage(page, size, 20, 100)
	q := s.db.WithContext(ctx).Model(&model.RagEvalCase{}).Where("dataset_id = ?", strings.TrimSpace(datasetID))
	if ch := strings.TrimSpace(expectedChannel); ch != "" {
		q = q.Where("expected_channel = ?", strings.ToUpper(ch))
	}
	if bh := strings.TrimSpace(expectedBehavior); bh != "" {
		q = q.Where("expected_behavior = ?", strings.ToUpper(bh))
	}
	if enabled != nil {
		q = q.Where("enabled = ?", *enabled)
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(question LIKE ? OR external_id LIKE ? OR golden_doc_id LIKE ?)", like, like, like)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	var rows []model.RagEvalCase
	if total > 0 {
		if err := q.Order("id ASC").Offset(offset).Limit(safeSize).Find(&rows).Error; err != nil {
			return nil, err
		}
	}
	items := make([]CaseResponse, 0, len(rows))
	for i := range rows {
		items = append(items, toCaseResponse(&rows[i]))
	}
	return &PageResponse[CaseResponse]{
		Total: total,
		Page:  safePage,
		Size:  safeSize,
		Items: items,
	}, nil
}

// CreateCase 在指定数据集中新增单条评测用例。
func (s *Service) CreateCase(ctx context.Context, datasetID string, req CaseSaveRequest) (*CaseResponse, error) {
	ds, err := s.requireDataset(ctx, datasetID)
	if err != nil {
		return nil, err
	}
	row, err := normalizeCaseDraft(ds.DatasetID, req, nil)
	if err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		return refreshDatasetCaseCountTx(tx, ds.DatasetID)
	}); err != nil {
		return nil, err
	}
	dto := toCaseResponse(&row)
	return &dto, nil
}

// UpdateCase 更新指定评测用例。
func (s *Service) UpdateCase(ctx context.Context, caseID string, req CaseSaveRequest) (*CaseResponse, error) {
	var existing model.RagEvalCase
	if err := s.db.WithContext(ctx).Where("case_id = ?", strings.TrimSpace(caseID)).First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("评测用例不存在")
		}
		return nil, err
	}
	updated, err := normalizeCaseDraft(existing.DatasetID, req, &existing)
	if err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.RagEvalCase{}).Where("id = ?", existing.ID).Updates(map[string]any{
			"external_id":       updated.ExternalID,
			"question":          updated.Question,
			"previous_question": updated.PreviousQuestion,
			"expected_channel":  updated.ExpectedChannel,
			"expected_behavior": updated.ExpectedBehavior,
			"expected_faq_id":   updated.ExpectedFAQID,
			"golden_doc_id":     updated.GoldenDocID,
			"evidence_json":     updated.EvidenceJSON,
			"reference_answer":  updated.ReferenceAnswer,
			"answer_check":      updated.AnswerCheck,
			"enabled":           updated.Enabled,
			"updated_at":        updated.UpdatedAt,
		}).Error; err != nil {
			return err
		}
		return refreshDatasetCaseCountTx(tx, existing.DatasetID)
	}); err != nil {
		return nil, err
	}
	dto := toCaseResponse(&updated)
	return &dto, nil
}

// DeleteCase 删除单条评测用例并刷新数据集计数。
func (s *Service) DeleteCase(ctx context.Context, caseID string) error {
	var existing model.RagEvalCase
	if err := s.db.WithContext(ctx).Where("case_id = ?", strings.TrimSpace(caseID)).First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errcode.IllegalParam("评测用例不存在")
		}
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("case_id = ?", existing.CaseID).Delete(&model.RagEvalCase{}).Error; err != nil {
			return err
		}
		return refreshDatasetCaseCountTx(tx, existing.DatasetID)
	})
}

// ImportJSONL 批量解析 JSONL 文本并按 external_id 幂等写入或更新评测用例。
func (s *Service) ImportJSONL(ctx context.Context, datasetID, casesJSONL, referencesJSONL string) (*ImportResponse, error) {
	ds, err := s.requireDataset(ctx, datasetID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(casesJSONL) == "" {
		return nil, errcode.IllegalParam("导入内容不能为空")
	}

	refByID := make(map[string]string)
	if strings.TrimSpace(referencesJSONL) != "" {
		refLines := strings.Split(strings.ReplaceAll(referencesJSONL, "\r\n", "\n"), "\n")
		for idx, rawLine := range refLines {
			line := strings.TrimSpace(stripUTF8BOM(rawLine))
			if line == "" {
				continue
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				return nil, errcode.IllegalParam(fmt.Sprintf("参考答案第 %d 行 JSON 格式不正确", idx+1))
			}
			id := strings.TrimSpace(firstString(obj, "id"))
			ref := strings.TrimSpace(firstString(obj, "reference"))
			if id != "" && ref != "" {
				refByID[id] = ref
			}
		}
	}

	created := 0
	updated := 0
	skipped := 0
	errs := make([]string, 0)
	lines := strings.Split(strings.ReplaceAll(casesJSONL, "\r\n", "\n"), "\n")

	txErr := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for idx, rawLine := range lines {
			line := strings.TrimSpace(stripUTF8BOM(rawLine))
			if line == "" {
				continue
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				skipped++
				errs = append(errs, fmt.Sprintf("第 %d 行 JSON 解析失败", idx+1))
				continue
			}
			question := strings.TrimSpace(firstString(obj, "question"))
			if question == "" {
				skipped++
				errs = append(errs, fmt.Sprintf("第 %d 行缺少 question 字段", idx+1))
				continue
			}
			externalID := strings.TrimSpace(firstString(obj, "id", "external_id", "externalId"))
			ref := strings.TrimSpace(firstString(obj, "reference", "reference_answer", "referenceAnswer"))
			if ref == "" && externalID != "" {
				ref = refByID[externalID]
			}
			behavior := strings.ToUpper(strings.TrimSpace(firstString(obj, "expected_behavior", "expectedBehavior")))
			if behavior == "" {
				behavior = "ANSWER"
			}
			expChannel := strings.ToUpper(strings.TrimSpace(firstString(obj, "expected_channel", "expectedChannel")))
			if expChannel == "" {
				if behavior == "ANSWER" {
					expChannel = "ANY"
				} else {
					expChannel = "REJECT"
				}
			}

			var evidence []string
			if rawEv, hasEv := obj["evidence"]; hasEv && rawEv != nil {
				if arr, ok := rawEv.([]any); ok {
					for _, item := range arr {
						if sVal, isStr := item.(string); isStr && strings.TrimSpace(sVal) != "" {
							evidence = append(evidence, strings.TrimSpace(sVal))
						}
					}
				}
			}

			enabledVal := true
			if rawEn, hasEn := obj["enabled"]; hasEn && rawEn != nil {
				if bVal, isBool := rawEn.(bool); isBool {
					enabledVal = bVal
				}
			}

			var existingPtr *model.RagEvalCase
			if externalID != "" {
				var found model.RagEvalCase
				if findErr := tx.Where("dataset_id = ? AND external_id = ?", ds.DatasetID, externalID).First(&found).Error; findErr == nil {
					existingPtr = &found
					if ref == "" && strings.TrimSpace(found.ReferenceAnswer) != "" {
						ref = found.ReferenceAnswer
					}
				}
			}

			draftReq := CaseSaveRequest{
				ExternalID:       externalID,
				Question:         question,
				PreviousQuestion: firstString(obj, "previous_question", "previousQuestion"),
				ExpectedChannel:  expChannel,
				ExpectedBehavior: behavior,
				ExpectedFAQID:    firstString(obj, "expected_faq_id", "expectedFaqId"),
				GoldenDocID:      firstString(obj, "doc_id", "golden_doc_id", "goldenDocId"),
				Evidence:         evidence,
				ReferenceAnswer:  ref,
				AnswerCheck:      firstString(obj, "answer_check", "answerCheck"),
				Enabled:          &enabledVal,
			}
			row, normErr := normalizeCaseDraft(ds.DatasetID, draftReq, existingPtr)
			if normErr != nil {
				skipped++
				errs = append(errs, fmt.Sprintf("第 %d 行：%v", idx+1, normErr.Error()))
				continue
			}

			if existingPtr == nil {
				if err := tx.Create(&row).Error; err != nil {
					return err
				}
				created++
			} else {
				if err := tx.Model(&model.RagEvalCase{}).Where("id = ?", existingPtr.ID).Updates(map[string]any{
					"external_id":       row.ExternalID,
					"question":          row.Question,
					"previous_question": row.PreviousQuestion,
					"expected_channel":  row.ExpectedChannel,
					"expected_behavior": row.ExpectedBehavior,
					"expected_faq_id":   row.ExpectedFAQID,
					"golden_doc_id":     row.GoldenDocID,
					"evidence_json":     row.EvidenceJSON,
					"reference_answer":  row.ReferenceAnswer,
					"answer_check":      row.AnswerCheck,
					"enabled":           row.Enabled,
					"updated_at":        row.UpdatedAt,
				}).Error; err != nil {
					return err
				}
				updated++
			}
		}
		return refreshDatasetCaseCountTx(tx, ds.DatasetID)
	})
	if txErr != nil {
		return nil, txErr
	}

	refreshed, err := s.requireDataset(ctx, ds.DatasetID)
	if err != nil {
		return nil, err
	}
	return &ImportResponse{
		Created:    created,
		Updated:    updated,
		Skipped:    skipped,
		TotalCount: refreshed.CaseCount,
		Errors:     errs,
	}, nil
}

// ListRuns 分页查询评测批次列表。
func (s *Service) ListRuns(ctx context.Context, runType, status, datasetID string, page, size int) (*PageResponse[RunResponse], error) {
	safePage, safeSize, offset := sanitizePage(page, size, 20, 50)
	q := s.db.WithContext(ctx).Model(&model.RagEvalRun{})
	if rt := strings.TrimSpace(runType); rt != "" {
		q = q.Where("run_type = ?", rt)
	}
	if st := strings.TrimSpace(status); st != "" {
		q = q.Where("status = ?", st)
	}
	if ds := strings.TrimSpace(datasetID); ds != "" {
		q = q.Where("dataset_id = ?", ds)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	var rows []model.RagEvalRun
	if total > 0 {
		if err := q.Order("created_at DESC, id DESC").Offset(offset).Limit(safeSize).Find(&rows).Error; err != nil {
			return nil, err
		}
	}
	items := make([]RunResponse, 0, len(rows))
	for i := range rows {
		items = append(items, toRunResponse(&rows[i]))
	}
	return &PageResponse[RunResponse]{
		Total: total,
		Page:  safePage,
		Size:  safeSize,
		Items: items,
	}, nil
}

// GetRun 查询单个评测批次详情。
func (s *Service) GetRun(ctx context.Context, runID string) (*RunResponse, error) {
	run, err := s.requireRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	dto := toRunResponse(run)
	return &dto, nil
}

// StartOfflineRun 发起离线数据集基准评测并在后台异步执行。
func (s *Service) StartOfflineRun(ctx context.Context, req StartRunRequest, operator string) (*RunResponse, error) {
	ds, err := s.requireDataset(ctx, req.DatasetID)
	if err != nil {
		return nil, err
	}
	trimmedName := strings.TrimSpace(req.Name)
	if utf8.RuneCountInString(trimmedName) > 128 {
		return nil, errcode.IllegalParam("批次名称不能超过 128 字")
	}
	var running int64
	if err := s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("status IN ?", []string{StatusQueued, StatusGenerating, StatusScoring}).
		Count(&running).Error; err != nil {
		return nil, err
	}
	if running > 0 {
		return nil, errcode.IllegalParam("当前已有正在执行的评测批次，请等待完成或取消后再发起")
	}

	mode := strings.ToUpper(strings.TrimSpace(req.ChannelMode))
	if mode == "" {
		mode = "DUAL_CHANNEL"
	}
	if _, ok := validChannelModes[mode]; !ok {
		return nil, errcode.IllegalParam("通道模式仅支持 DUAL_CHANNEL 或 RAG_ONLY")
	}
	if req.Limit != nil && *req.Limit <= 0 {
		return nil, errcode.IllegalParam("评测条数上限必须大于 0")
	}

	includeBridge := true
	if req.IncludeFAQBridge != nil {
		includeBridge = *req.IncludeFAQBridge
	}
	metrics := sanitizeMetrics(req.Metrics, AllMetrics)

	casesQuery := s.db.WithContext(ctx).Where("dataset_id = ? AND enabled = ?", ds.DatasetID, true).Order("id ASC")
	if req.Limit != nil && *req.Limit > 0 {
		casesQuery = casesQuery.Limit(*req.Limit)
	}
	var cases []model.RagEvalCase
	if err := casesQuery.Find(&cases).Error; err != nil {
		return nil, err
	}
	if len(cases) == 0 {
		return nil, errcode.IllegalParam("所选数据集暂无启用的评测用例")
	}

	now := time.Now()
	finalName := trimmedName
	if finalName == "" {
		finalName = fmt.Sprintf("%s-%s", clipEvalStr(ds.Name, 110), now.Format("0102-1504"))
	}
	metricsBytes, _ := json.Marshal(metrics)
	dsID := ds.DatasetID

	run := model.RagEvalRun{
		RunID:              ids.NewID(),
		Name:               finalName,
		RunType:            RunTypeOffline,
		ChannelMode:        mode,
		IncludeFAQBridge:   includeBridge,
		DatasetID:          &dsID,
		Status:             StatusQueued,
		TotalCases:         len(cases),
		GeneratedCases:     0,
		ScoredCases:        0,
		FailedCases:        0,
		MetricsJSON:        string(metricsBytes),
		ConfigSnapshotJSON: "{}",
		JudgeConfigJSON:    "{}",
		SummaryJSON:        "{}",
		ErrorMessage:       "",
		CreatedBy:          strings.TrimSpace(operator),
		CreatedAt:          now,
	}
	if err := s.db.WithContext(ctx).Create(&run).Error; err != nil {
		return nil, err
	}

	s.submitOfflineAsync(run, cases)
	dto := toRunResponse(&run)
	return &dto, nil
}

// StartOnlineSampleRun 发起线上真实问答 Trace 无参考抽样评测并在后台异步执行。
func (s *Service) StartOnlineSampleRun(ctx context.Context, req OnlineSampleRequest, operator string) (*RunResponse, error) {
	trimmedName := strings.TrimSpace(req.Name)
	if utf8.RuneCountInString(trimmedName) > 128 {
		return nil, errcode.IllegalParam("批次名称不能超过 128 字")
	}
	var running int64
	if err := s.db.WithContext(ctx).Model(&model.RagEvalRun{}).
		Where("status IN ?", []string{StatusQueued, StatusGenerating, StatusScoring}).
		Count(&running).Error; err != nil {
		return nil, err
	}
	if running > 0 {
		return nil, errcode.IllegalParam("当前已有正在执行的评测批次，请等待完成或取消后再发起")
	}

	var traces []model.RagEvalTrace
	var cleanIDs []string
	seenID := make(map[string]struct{})
	for _, id := range req.TraceIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" {
			if _, dup := seenID[trimmed]; !dup && len(cleanIDs) < 50 {
				seenID[trimmed] = struct{}{}
				cleanIDs = append(cleanIDs, trimmed)
			}
		}
	}

	if len(cleanIDs) > 0 {
		if err := s.db.WithContext(ctx).
			Where("trace_id IN ?", cleanIDs).
			Order("created_at DESC, id DESC").
			Find(&traces).Error; err != nil {
			return nil, err
		}
	} else {
		if req.SampleSize != nil && (*req.SampleSize <= 0 || *req.SampleSize > 50) {
			return nil, errcode.IllegalParam("抽样条数必须在 1 到 50 之间")
		}
		sampleLimit := 10
		if req.SampleSize != nil {
			sampleLimit = *req.SampleSize
		}
		startAt, err := parseOptionalTime(req.StartTime)
		if err != nil {
			return nil, err
		}
		endAt, err := parseOptionalTime(req.EndTime)
		if err != nil {
			return nil, err
		}

		q := s.db.WithContext(ctx).Model(&model.RagEvalTrace{})
		if ch := strings.TrimSpace(req.Channel); ch != "" {
			q = q.Where("channel = ?", ch)
		}
		if fb := strings.TrimSpace(req.Feedback); fb != "" {
			q = q.Where("feedback = ?", fb)
		}
		if st := strings.TrimSpace(req.AnswerStatus); st != "" {
			q = q.Where("answer_status = ?", st)
		}
		if req.FAQBridged != nil {
			q = q.Where("faq_bridged = ?", *req.FAQBridged)
		}
		if startAt != nil {
			q = q.Where("created_at >= ?", *startAt)
		}
		if endAt != nil {
			q = q.Where("created_at <= ?", *endAt)
		}

		var candidates []model.RagEvalTrace
		if err := q.Order("created_at DESC, id DESC").Limit(500).Find(&candidates).Error; err != nil {
			return nil, err
		}
		rand.Shuffle(len(candidates), func(i, j int) {
			candidates[i], candidates[j] = candidates[j], candidates[i]
		})
		if len(candidates) > sampleLimit {
			traces = candidates[:sampleLimit]
		} else {
			traces = candidates
		}
	}

	if len(traces) == 0 {
		return nil, errcode.IllegalParam("没有符合条件的线上问答 Trace 样本可供评测")
	}

	metrics := sanitizeMetrics(req.Metrics, OnlineDefaultMetrics)
	metricsBytes, _ := json.Marshal(metrics)
	now := time.Now()
	finalName := trimmedName
	if finalName == "" {
		finalName = "线上抽样评测-" + now.Format("0102-1504")
	}

	run := model.RagEvalRun{
		RunID:              ids.NewID(),
		Name:               finalName,
		RunType:            RunTypeOnline,
		ChannelMode:        "DUAL_CHANNEL",
		IncludeFAQBridge:   true,
		DatasetID:          nil,
		Status:             StatusQueued,
		TotalCases:         len(traces),
		GeneratedCases:     0,
		ScoredCases:        0,
		FailedCases:        0,
		MetricsJSON:        string(metricsBytes),
		ConfigSnapshotJSON: "{}",
		JudgeConfigJSON:    "{}",
		SummaryJSON:        "{}",
		ErrorMessage:       "",
		CreatedBy:          strings.TrimSpace(operator),
		CreatedAt:          now,
	}
	if err := s.db.WithContext(ctx).Create(&run).Error; err != nil {
		return nil, err
	}

	s.submitOnlineAsync(run, traces)
	dto := toRunResponse(&run)
	return &dto, nil
}

// CancelRun 请求安全取消正在运行或排队中的评测批次。
func (s *Service) CancelRun(ctx context.Context, runID string) (*RunResponse, error) {
	run, err := s.requireRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !IsRunningStatus(run.Status) {
		return nil, errcode.IllegalParam("当前批次已结束，无需取消")
	}
	s.requestCancel(ctx, run.RunID)
	refreshed, err := s.requireRun(ctx, run.RunID)
	if err != nil {
		return nil, err
	}
	dto := toRunResponse(refreshed)
	return &dto, nil
}

// CompareRuns 对比同裁判指纹的两个已完成评测批次。
func (s *Service) CompareRuns(ctx context.Context, beforeRunID, afterRunID string) (*CompareResponse, error) {
	bID := strings.TrimSpace(beforeRunID)
	aID := strings.TrimSpace(afterRunID)
	if bID == "" || aID == "" {
		return nil, errcode.IllegalParam("请同时选择基线批次与对比批次")
	}
	if bID == aID {
		return nil, errcode.IllegalParam("请选择两个不同的评测批次进行对比")
	}
	beforeRun, err := s.requireRun(ctx, bID)
	if err != nil {
		return nil, err
	}
	afterRun, err := s.requireRun(ctx, aID)
	if err != nil {
		return nil, err
	}

	var beforeRows, afterRows []model.RagEvalResult
	if err := s.db.WithContext(ctx).Where("run_id = ?", bID).Order("id ASC").Find(&beforeRows).Error; err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Where("run_id = ?", aID).Order("id ASC").Find(&afterRows).Error; err != nil {
		return nil, err
	}
	return CompareRunResults(beforeRun, beforeRows, afterRun, afterRows)
}

// ListResults 分页筛选某批评测的逐题明细。
func (s *Service) ListResults(ctx context.Context, runID, actualChannel, reviewStatus, expectedBehavior string, lowScoreOnly *bool, keyword string, page, size int) (*PageResponse[ResultResponse], error) {
	if _, err := s.requireRun(ctx, runID); err != nil {
		return nil, err
	}
	safePage, safeSize, offset := sanitizePage(page, size, 20, 100)
	q := s.db.WithContext(ctx).Model(&model.RagEvalResult{}).Where("run_id = ?", strings.TrimSpace(runID))
	if ch := strings.TrimSpace(actualChannel); ch != "" {
		q = q.Where("actual_channel = ?", ch)
	}
	if rv := strings.TrimSpace(reviewStatus); rv != "" {
		q = q.Where("review_status = ?", rv)
	}
	if bh := strings.TrimSpace(expectedBehavior); bh != "" {
		q = q.Where("expected_behavior = ?", bh)
	}
	if lowScoreOnly != nil && *lowScoreOnly {
		q = q.Where(
			"((faithfulness IS NOT NULL AND faithfulness < 0.6) OR "+
				"(response_relevancy IS NOT NULL AND response_relevancy < 0.6) OR "+
				"(context_precision IS NOT NULL AND context_precision < 0.6) OR "+
				"(context_recall IS NOT NULL AND context_recall < 0.6) OR "+
				"(factual_correctness IS NOT NULL AND factual_correctness < 0.6) OR "+
				"source_evidence_passed = ? OR routing_matched = ? OR review_status = ?)",
			false, false, "GENERATION_FAILURE",
		)
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(user_input LIKE ? OR external_id LIKE ?)", like, like)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	var rows []model.RagEvalResult
	if total > 0 {
		if err := q.Order("id ASC").Offset(offset).Limit(safeSize).Find(&rows).Error; err != nil {
			return nil, err
		}
	}
	items := make([]ResultResponse, 0, len(rows))
	for i := range rows {
		items = append(items, toResultResponse(&rows[i]))
	}
	return &PageResponse[ResultResponse]{
		Total: total,
		Page:  safePage,
		Size:  safeSize,
		Items: items,
	}, nil
}

// GetResult 查询单条评测明细。
func (s *Service) GetResult(ctx context.Context, resultID string) (*ResultResponse, error) {
	row, err := s.requireResult(ctx, resultID)
	if err != nil {
		return nil, err
	}
	dto := toResultResponse(row)
	return &dto, nil
}

// ReviewResult 更新单题人工复核状态与备注。
func (s *Service) ReviewResult(ctx context.Context, resultID, reviewStatus, reviewNote string) (*ResultResponse, error) {
	row, err := s.requireResult(ctx, resultID)
	if err != nil {
		return nil, err
	}
	st := strings.ToUpper(strings.TrimSpace(reviewStatus))
	if _, ok := validReviewStatuses[st]; !ok {
		return nil, errcode.IllegalParam("无效的复核状态")
	}
	note := strings.TrimSpace(reviewNote)
	if utf8.RuneCountInString(note) > 512 {
		return nil, errcode.IllegalParam("复核备注不能超过 512 字")
	}
	if err := s.db.WithContext(ctx).Model(&model.RagEvalResult{}).
		Where("result_id = ?", row.ResultID).
		Updates(map[string]any{
			"review_status": st,
			"review_note":   note,
		}).Error; err != nil {
		return nil, err
	}
	row.ReviewStatus = st
	row.ReviewNote = note
	dto := toResultResponse(row)
	return &dto, nil
}

// ListTraces 分页查询线上真实问答 Trace 快照。
func (s *Service) ListTraces(ctx context.Context, channel, feedback, answerStatus string, faqBridged *bool, keyword, startTimeRaw, endTimeRaw string, page, size int) (*PageResponse[TraceResponse], error) {
	startAt, err := parseOptionalTime(startTimeRaw)
	if err != nil {
		return nil, err
	}
	endAt, err := parseOptionalTime(endTimeRaw)
	if err != nil {
		return nil, err
	}
	safePage, safeSize, offset := sanitizePage(page, size, 20, 100)

	q := s.db.WithContext(ctx).Model(&model.RagEvalTrace{})
	if ch := strings.TrimSpace(channel); ch != "" {
		q = q.Where("channel = ?", ch)
	}
	if fb := strings.TrimSpace(feedback); fb != "" {
		q = q.Where("feedback = ?", fb)
	}
	if st := strings.TrimSpace(answerStatus); st != "" {
		q = q.Where("answer_status = ?", st)
	}
	if faqBridged != nil {
		q = q.Where("faq_bridged = ?", *faqBridged)
	}
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(user_question LIKE ? OR answer_text LIKE ?)", like, like)
	}
	if startAt != nil {
		q = q.Where("created_at >= ?", *startAt)
	}
	if endAt != nil {
		q = q.Where("created_at <= ?", *endAt)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, err
	}
	var rows []model.RagEvalTrace
	if total > 0 {
		if err := q.Order("created_at DESC, id DESC").Offset(offset).Limit(safeSize).Find(&rows).Error; err != nil {
			return nil, err
		}
	}
	items := make([]TraceResponse, 0, len(rows))
	for i := range rows {
		items = append(items, toTraceResponse(&rows[i]))
	}
	return &PageResponse[TraceResponse]{
		Total: total,
		Page:  safePage,
		Size:  safeSize,
		Items: items,
	}, nil
}

// PromoteTrace 将单条线上问答 Trace 一键沉淀为回归评测用例。
func (s *Service) PromoteTrace(ctx context.Context, traceID string, req PromoteTraceRequest) (*CaseResponse, error) {
	var trace model.RagEvalTrace
	if err := s.db.WithContext(ctx).Where("trace_id = ?", strings.TrimSpace(traceID)).First(&trace).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("线上追踪记录不存在")
		}
		return nil, err
	}
	shortID := trace.TraceID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	matchedFAQ := ""
	if trace.MatchedFAQID != nil {
		matchedFAQ = *trace.MatchedFAQID
	}
	answerCheck := strings.TrimSpace(req.AnswerCheck)
	if answerCheck == "" {
		answerCheck = "来源线上真实问答 Trace 沉淀"
	}
	enabled := true
	return s.CreateCase(ctx, req.DatasetID, CaseSaveRequest{
		ExternalID:       "trace-" + shortID,
		Question:         clipEvalStr(trace.UserQuestion, 2000),
		PreviousQuestion: "",
		ExpectedChannel:  nonEmptyStr(req.ExpectedChannel, "ANY"),
		ExpectedBehavior: nonEmptyStr(req.ExpectedBehavior, "ANSWER"),
		ExpectedFAQID:    matchedFAQ,
		GoldenDocID:      "",
		Evidence:         []string{},
		ReferenceAnswer:  req.ReferenceAnswer,
		AnswerCheck:      answerCheck,
		Enabled:          &enabled,
	})
}

// PurgeExpiredTraces 按保留期分批清理过期线上 Trace（兼容 MySQL 与 SQLite）。
func (s *Service) PurgeExpiredTraces(ctx context.Context) (int, error) {
	if !s.cfg.Enabled || !s.cfg.TraceEnabled || s.cfg.TraceRetentionDays <= 0 {
		return 0, nil
	}
	const batchSize = 500
	cutoff := time.Now().AddDate(0, 0, -s.cfg.TraceRetentionDays)
	totalDeleted := 0
	for {
		var batchIDs []int64
		if err := s.db.WithContext(ctx).Model(&model.RagEvalTrace{}).
			Where("created_at < ?", cutoff).
			Order("id ASC").
			Limit(batchSize).
			Pluck("id", &batchIDs).Error; err != nil {
			return totalDeleted, err
		}
		if len(batchIDs) == 0 {
			break
		}
		res := s.db.WithContext(ctx).Where("id IN ?", batchIDs).Delete(&model.RagEvalTrace{})
		if res.Error != nil {
			return totalDeleted, res.Error
		}
		deleted := int(res.RowsAffected)
		totalDeleted += deleted
		if deleted < batchSize {
			break
		}
	}
	if totalDeleted > 0 {
		logger.L().Info("线上 RAG Trace 过期清理完成", zap.Int("deleted", totalDeleted))
	}
	return totalDeleted, nil
}

func (s *Service) requireDataset(ctx context.Context, datasetID string) (*model.RagEvalDataset, error) {
	id := strings.TrimSpace(datasetID)
	if id == "" {
		return nil, errcode.IllegalParam("数据集编号不能为空")
	}
	var ds model.RagEvalDataset
	if err := s.db.WithContext(ctx).Where("dataset_id = ?", id).First(&ds).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("评测数据集不存在")
		}
		return nil, err
	}
	return &ds, nil
}

func (s *Service) requireRun(ctx context.Context, runID string) (*model.RagEvalRun, error) {
	id := strings.TrimSpace(runID)
	if id == "" {
		return nil, errcode.IllegalParam("评测批次编号不能为空")
	}
	var run model.RagEvalRun
	if err := s.db.WithContext(ctx).Where("run_id = ?", id).First(&run).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("评测批次不存在")
		}
		return nil, err
	}
	return &run, nil
}

func (s *Service) requireResult(ctx context.Context, resultID string) (*model.RagEvalResult, error) {
	id := strings.TrimSpace(resultID)
	if id == "" {
		return nil, errcode.IllegalParam("结果编号不能为空")
	}
	var row model.RagEvalResult
	if err := s.db.WithContext(ctx).Where("result_id = ?", id).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.IllegalParam("评测明细不存在")
		}
		return nil, err
	}
	return &row, nil
}

func normalizeCaseDraft(datasetID string, req CaseSaveRequest, existing *model.RagEvalCase) (model.RagEvalCase, error) {
	question := strings.TrimSpace(req.Question)
	if question == "" || utf8.RuneCountInString(question) > 2000 {
		return model.RagEvalCase{}, errcode.IllegalParam("问题正文不能为空且不超过 2000 字")
	}
	expChannel := strings.ToUpper(strings.TrimSpace(req.ExpectedChannel))
	if expChannel == "" {
		expChannel = "ANY"
	}
	if _, ok := validExpectedChannels[expChannel]; !ok {
		return model.RagEvalCase{}, errcode.IllegalParam("预期通道只能为 ANY、FAQ、RAG 或 REJECT")
	}
	expBehavior := strings.ToUpper(strings.TrimSpace(req.ExpectedBehavior))
	if expBehavior == "" {
		expBehavior = "ANSWER"
	}
	if _, ok := validExpectedBehaviors[expBehavior]; !ok {
		return model.RagEvalCase{}, errcode.IllegalParam("预期行为只能为 ANSWER、NO_ANSWER 或 OUT_OF_SCOPE")
	}
	extID := strings.TrimSpace(req.ExternalID)
	if utf8.RuneCountInString(extID) > 64 {
		return model.RagEvalCase{}, errcode.IllegalParam("外部题号不超过 64 字")
	}
	prevQ := strings.TrimSpace(req.PreviousQuestion)
	if utf8.RuneCountInString(prevQ) > 1000 {
		return model.RagEvalCase{}, errcode.IllegalParam("上文追问不超过 1000 字")
	}
	ansCheck := strings.TrimSpace(req.AnswerCheck)
	if utf8.RuneCountInString(ansCheck) > 512 {
		return model.RagEvalCase{}, errcode.IllegalParam("检查要点不超过 512 字")
	}

	evBytes, _ := json.Marshal(nonNilSlice(req.Evidence))
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	now := time.Now()
	caseID := ids.NewID()
	createdAt := now
	if existing != nil {
		caseID = existing.CaseID
		createdAt = existing.CreatedAt
	}

	return model.RagEvalCase{
		CaseID:           caseID,
		DatasetID:        datasetID,
		ExternalID:       extID,
		Question:         question,
		PreviousQuestion: prevQ,
		ExpectedChannel:  expChannel,
		ExpectedBehavior: expBehavior,
		ExpectedFAQID:    strings.TrimSpace(req.ExpectedFAQID),
		GoldenDocID:      strings.TrimSpace(req.GoldenDocID),
		EvidenceJSON:     string(evBytes),
		ReferenceAnswer:  strings.TrimSpace(req.ReferenceAnswer),
		AnswerCheck:      ansCheck,
		Enabled:          enabled,
		CreatedAt:        createdAt,
		UpdatedAt:        now,
	}, nil
}

func refreshDatasetCaseCountTx(tx *gorm.DB, datasetID string) error {
	var cnt int64
	if err := tx.Model(&model.RagEvalCase{}).Where("dataset_id = ?", datasetID).Count(&cnt).Error; err != nil {
		return err
	}
	return tx.Model(&model.RagEvalDataset{}).
		Where("dataset_id = ?", datasetID).
		Updates(map[string]any{
			"case_count": int(cnt),
			"updated_at": time.Now(),
		}).Error
}

func toDatasetResponse(ds *model.RagEvalDataset) DatasetResponse {
	return DatasetResponse{
		DatasetID:   ds.DatasetID,
		Name:        ds.Name,
		Description: ds.Description,
		CaseCount:   ds.CaseCount,
		CreatedBy:   ds.CreatedBy,
		CreatedAt:   ds.CreatedAt,
		UpdatedAt:   ds.UpdatedAt,
	}
}

func toCaseResponse(c *model.RagEvalCase) CaseResponse {
	return CaseResponse{
		CaseID:           c.CaseID,
		DatasetID:        c.DatasetID,
		ExternalID:       c.ExternalID,
		Question:         c.Question,
		PreviousQuestion: c.PreviousQuestion,
		ExpectedChannel:  c.ExpectedChannel,
		ExpectedBehavior: c.ExpectedBehavior,
		ExpectedFAQID:    c.ExpectedFAQID,
		GoldenDocID:      c.GoldenDocID,
		Evidence:         parseStringSlice(c.EvidenceJSON),
		ReferenceAnswer:  c.ReferenceAnswer,
		AnswerCheck:      c.AnswerCheck,
		Enabled:          c.Enabled,
		CreatedAt:        c.CreatedAt,
		UpdatedAt:        c.UpdatedAt,
	}
}

func toRunResponse(r *model.RagEvalRun) RunResponse {
	return RunResponse{
		RunID:            r.RunID,
		Name:             r.Name,
		RunType:          r.RunType,
		ChannelMode:      r.ChannelMode,
		IncludeFAQBridge: r.IncludeFAQBridge,
		DatasetID:        r.DatasetID,
		Status:           r.Status,
		TotalCases:       r.TotalCases,
		GeneratedCases:   r.GeneratedCases,
		ScoredCases:      r.ScoredCases,
		FailedCases:      r.FailedCases,
		Metrics:          parseStringSlice(r.MetricsJSON),
		ConfigSnapshot:   parseJSONObject(r.ConfigSnapshotJSON),
		JudgeConfig:      parseJSONObject(r.JudgeConfigJSON),
		Summary:          parseJSONObject(r.SummaryJSON),
		ErrorMessage:     r.ErrorMessage,
		CreatedBy:        r.CreatedBy,
		StartedAt:        r.StartedAt,
		FinishedAt:       r.FinishedAt,
		CreatedAt:        r.CreatedAt,
	}
}

func toResultResponse(r *model.RagEvalResult) ResultResponse {
	return ResultResponse{
		ResultID:             r.ResultID,
		RunID:                r.RunID,
		CaseID:               r.CaseID,
		ExternalID:           r.ExternalID,
		TraceID:              r.TraceID,
		UserInput:            r.UserInput,
		PreviousQuestion:     r.PreviousQuestion,
		RewrittenQueries:     parseStringSlice(r.RewrittenQueriesJSON),
		Intent:               r.Intent,
		RetrievalStrategy:    r.RetrievalStrategy,
		AgentTrace:           parseJSONObjectList(r.AgentTraceJSON),
		ExpectedChannel:      r.ExpectedChannel,
		ActualChannel:        r.ActualChannel,
		RoutingMatched:       r.RoutingMatched,
		ExpectedBehavior:     r.ExpectedBehavior,
		MatchedFAQID:         r.MatchedFAQID,
		FAQBridged:           r.FAQBridged,
		AnswerStatus:         r.AnswerStatus,
		AnswerText:           r.AnswerText,
		ReferenceAnswer:      r.ReferenceAnswer,
		RetrievedContexts:    parseContextSnippets(r.RetrievedContextsJSON, nil),
		UsedSourceIDs:        parseStringSlice(r.UsedSourceIDsJSON),
		RerankStatus:         r.RerankStatus,
		ElapsedMs:            r.ElapsedMs,
		RerankMs:             r.RerankMs,
		SourceEvidencePassed: r.SourceEvidencePassed,
		MissingEvidence:      parseStringSlice(r.MissingEvidenceJSON),
		Faithfulness:         r.Faithfulness,
		ResponseRelevancy:    r.ResponseRelevancy,
		ContextPrecision:     r.ContextPrecision,
		ContextRecall:        r.ContextRecall,
		FactualCorrectness:   r.FactualCorrectness,
		MetricDetails:        parseJSONObject(r.MetricDetailsJSON),
		Errors:               parseJSONObject(r.ErrorsJSON),
		ReviewStatus:         r.ReviewStatus,
		ReviewNote:           r.ReviewNote,
		CreatedAt:            r.CreatedAt,
	}
}

func toTraceResponse(t *model.RagEvalTrace) TraceResponse {
	return TraceResponse{
		TraceID:           t.TraceID,
		ConversationID:    t.ConversationID,
		SessionID:         t.SessionID,
		UserMessageID:     t.UserMessageID,
		AIMessageID:       t.AIMessageID,
		Channel:           t.Channel,
		MatchedFAQID:      t.MatchedFAQID,
		FAQMatchType:      t.FAQMatchType,
		FAQBridged:        t.FAQBridged,
		UserQuestion:      t.UserQuestion,
		RewrittenQueries:  parseStringSlice(t.RewrittenQueriesJSON),
		Intent:            t.Intent,
		RetrievalStrategy: t.RetrievalStrategy,
		AgentTrace:        parseJSONObjectList(t.AgentTraceJSON),
		RetrievedContexts: parseContextSnippets(t.RetrievedContextsJSON, nil),
		UsedSourceIDs:     parseStringSlice(t.UsedSourceIDsJSON),
		AnswerText:        t.AnswerText,
		AnswerStatus:      t.AnswerStatus,
		RerankStatus:      t.RerankStatus,
		PromptRevisions:   parseJSONObject(t.PromptRevisionsJSON),
		IndexSignature:    t.IndexSignature,
		ElapsedMs:         t.ElapsedMs,
		RerankMs:          t.RerankMs,
		Feedback:          t.Feedback,
		CreatedAt:         t.CreatedAt,
	}
}

func sanitizeMetrics(requested []string, defaults []string) []string {
	if len(requested) == 0 {
		return append([]string(nil), defaults...)
	}
	allowed := make(map[string]struct{}, len(AllMetrics))
	for _, m := range AllMetrics {
		allowed[m] = struct{}{}
	}
	seen := make(map[string]struct{})
	var valid []string
	for _, m := range requested {
		trimmed := strings.TrimSpace(m)
		if _, ok := allowed[trimmed]; ok {
			if _, dup := seen[trimmed]; !dup {
				seen[trimmed] = struct{}{}
				valid = append(valid, trimmed)
			}
		}
	}
	if len(valid) == 0 {
		return append([]string(nil), defaults...)
	}
	return valid
}

func sanitizePage(page, size, defaultSize, maxSize int) (int, int, int) {
	safePage := page
	if safePage < 1 {
		safePage = 1
	}
	safeSize := size
	if safeSize < 1 {
		safeSize = defaultSize
	} else if safeSize > maxSize {
		safeSize = maxSize
	}
	return safePage, safeSize, (safePage - 1) * safeSize
}

func parseOptionalTime(raw string) (*time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, trimmed, time.Local); err == nil {
			return &t, nil
		}
	}
	return nil, errcode.IllegalParam("时间格式应为 yyyy-MM-ddTHH:mm:ss 或 yyyy-MM-dd HH:mm:ss")
}

func resolveDefaultFilePath(configured, relFromRepoRoot string) string {
	var candidates []string
	if strings.TrimSpace(configured) != "" {
		candidates = append(candidates, strings.TrimSpace(configured))
	}
	if relFromRepoRoot != "" {
		candidates = append(candidates,
			relFromRepoRoot,
			filepath.Join("..", relFromRepoRoot),
			filepath.Join("..", "..", relFromRepoRoot),
			filepath.Join("..", "..", "..", relFromRepoRoot),
			filepath.Join("..", "..", "..", "..", relFromRepoRoot),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func stripUTF8BOM(s string) string {
	return strings.TrimPrefix(s, "\uFEFF")
}

func optionalStringPtr(raw string, maxRunes int) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	clipped := clipEvalStr(trimmed, maxRunes)
	return &clipped
}

func clipEvalStr(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

func nonEmptyStr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
