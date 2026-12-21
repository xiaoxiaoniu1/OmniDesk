package eval

import (
	"context"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"gorm.io/gorm"
)

// readPage 在同一组过滤条件下计数和读取，超出末页时不计算可能溢出的偏移量。
func readPage[Row, Item any](q *gorm.DB, page, size, maxSize int, order string, convert func(*Row) Item) (*PageResponse[Item], error) {
	if size < 1 {
		size = 20
	}
	result := &PageResponse[Item]{Page: max(1, page), Size: min(size, maxSize), Items: []Item{}}
	if err := q.Count(&result.Total).Error; err != nil {
		return nil, err
	}
	if result.Total == 0 || int64(result.Page-1) > (result.Total-1)/int64(result.Size) {
		return result, nil
	}
	var rows []Row
	if err := q.Order(order).Offset((result.Page - 1) * result.Size).Limit(result.Size).Find(&rows).Error; err != nil {
		return nil, err
	}
	result.Items = make([]Item, len(rows))
	for i := range rows {
		result.Items[i] = convert(&rows[i])
	}
	return result, nil
}

func runningRuns(db *gorm.DB) *gorm.DB {
	return db.Model(&model.RagEvalRun{}).Where("status IN ?", []string{StatusQueued, StatusGenerating, StatusScoring})
}

func (s *Service) traceQuery(ctx context.Context, channel, feedback, answerStatus string, faqBridged *bool, startTimeRaw, endTimeRaw string) (*gorm.DB, error) {
	startAt, err := parseOptionalTime(startTimeRaw)
	if err != nil {
		return nil, err
	}
	endAt, err := parseOptionalTime(endTimeRaw)
	if err != nil {
		return nil, err
	}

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

	if startAt != nil {
		q = q.Where("created_at >= ?", *startAt)
	}
	if endAt != nil {
		q = q.Where("created_at <= ?", *endAt)
	}
	return q, nil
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
