package faq

import (
	"cmp"
	"context"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/faqengine"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
)

func (s *Service) FlushQueryLogs() {
	if s != nil {
		s.logs.flush(context.Background())
	}
}

func (s *Service) enqueueQueryLog(conversationID, customerID, rawQuestion, norm string, result matchResult, elapsed time.Duration) {
	if s.logs == nil {
		return
	}
	row := model.FAQQueryLog{
		QueryID: ids.NewID(), ConversationID: conversationID, CustomerID: customerID,
		QuestionHash: faqengine.SHA256Hex(cmp.Or(norm, rawQuestion)),
		MatchType:    cmp.Or(result.method, "MISS"), Top2Score: result.top2,
		LatencyMs: int(elapsed.Milliseconds()), CreatedAt: time.Now(),
	}
	if s.cfg.LogRawQuestion {
		row.RawQuestion = rawQuestion
		if len(rawQuestion) > 1000 {
			runes := []rune(rawQuestion)
			row.RawQuestion = string(runes[:min(1000, len(runes))])
		}
	}
	if result.detail != nil {
		id, score, confidence := result.detail.FAQID, result.score, result.confidence
		row.MatchedFAQID, row.Score, row.Confidence = &id, &score, &confidence
	}
	s.logs.add(row)
}

func (s *Service) writeLogBatch(rows []model.FAQQueryLog) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.db.WithContext(ctx).CreateInBatches(&rows, 100).Error; err != nil {
		logger.L().Warn("FAQ 查询日志写入失败", zap.Int("rows", len(rows)))
	}
}

// PurgeExpiredQueryLogs 按保留天数分批清理过期 FAQ 查询日志（兼容 MySQL 与 SQLite）。
func (s *Service) PurgeExpiredQueryLogs(ctx context.Context) (int, error) {
	days := s.cfg.QueryLogRetentionDays
	if days <= 0 || s.db == nil {
		return 0, nil
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	const (
		batchSize  = 500
		maxBatches = 5
	)
	total := 0
	for i := 0; i < maxBatches; i++ {
		var batchIDs []int64
		if err := s.db.WithContext(ctx).
			Model(&model.FAQQueryLog{}).
			Where("created_at < ?", cutoff).
			Order("id ASC").
			Limit(batchSize).
			Pluck("id", &batchIDs).Error; err != nil {
			return total, err
		}
		if len(batchIDs) == 0 {
			break
		}
		res := s.db.WithContext(ctx).
			Where("id IN ?", batchIDs).
			Delete(&model.FAQQueryLog{})
		if res.Error != nil {
			return total, res.Error
		}
		total += int(res.RowsAffected)
		if len(batchIDs) < batchSize {
			break
		}
	}
	return total, nil
}
