package eventbus

import (
	"context"
	"errors"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

func (b *Bus) processRealtimeEnvelope(ctx context.Context, env kafkaOutboxEnvelope) error {
	stored, convID, frame, err := ws.ParseOutboxPayload(env.EventID, env.PayloadJSON)
	if err != nil {
		// 无法解析的坏载荷直接视为已完成，避免死循环阻塞队列
		logger.L().Warn("malformed outbox realtime payload skipped",
			zap.String("eventId", env.EventID),
			zap.Error(err),
		)
		return nil
	}
	if convID == "" {
		convID = env.AggregateID
	}
	rt := b.getDeps().realtimePort
	if rt == nil {
		return nil
	}
	return rt.DeliverToAudience(ctx, port.AudienceDelivery{
		EventID:         env.EventID,
		Audience:        stored.Audience,
		ConversationID:  convID,
		CustomerID:      stored.CustomerID,
		AssignedStaffID: stored.AssignedStaffID,
		SkipSessionID:   stored.SkipSessionID,
		FrameJSON:       frame,
	})
}

// DrainOnce 可独立于轮询循环执行，Stop 也会等待手动扫描派生的任务。
func (b *Bus) DrainOnce(ctx context.Context) {
	b.lifecycleMu.Lock()
	b.wg.Add(1)
	b.lifecycleMu.Unlock()
	defer b.wg.Done()
	b.claimAndDispatchByIDs(ctx, nil)
}

// 通知只是缩小扫描范围，不能跳过重试退避或抢走有效租约。
func dueOutbox(db *gorm.DB, now time.Time) *gorm.DB {
	return db.Model(&model.IMOutbox{}).
		Where("status IN ? AND next_retry_at <= ? AND (lease_until IS NULL OR lease_until < ?)",
			[]string{"PENDING", "PROCESSING"}, now, now)
}

func (b *Bus) claimAndDispatchByIDs(ctx context.Context, ids []string) {
	if b.db == nil || ctx.Err() != nil {
		return
	}
	// 手动扫描的调用方可能使用 Background。扫描返回时只取消同步工作，
	// 异步 AI 仍由原始请求与总线停机共同控制。
	scan, cancel := b.deliveryContext(ctx)
	defer cancel()
	query := dueOutbox(b.db.WithContext(scan), time.Now()).Order("id ASC")
	if len(ids) == 0 {
		// 本地推理饱和时，避免队首 AI 事件占满每批扫描名额，阻塞实时投递。
		if b.kafkaWriter.Load() == nil && len(b.aiSem) == cap(b.aiSem) {
			query = query.Where("event_type <> ?", ws.EventAIReplyRequested)
		}
		query = query.Limit(b.batchSize())
	} else {
		query = query.Where("event_id IN ?", ids)
	}
	var rows []model.IMOutbox
	if err := query.Find(&rows).Error; err != nil {
		if scan.Err() == nil {
			logger.L().Warn("outbox scan failed")
		}
		return
	}
	for i := range rows {
		if scan.Err() != nil {
			return
		}
		row := &rows[i]
		writer := b.kafkaWriter.Load()
		localAI := writer == nil && row.EventType == ws.EventAIReplyRequested
		if localAI {
			// 本机容量耗尽时保留未领取的记录，不消耗租期或重试次数。
			select {
			case b.aiSem <- struct{}{}:
			default:
				continue
			}
		}
		env, claimed := b.claim(scan, row)
		if !claimed {
			if localAI {
				<-b.aiSem
			}
			continue
		}
		if writer != nil && b.publish(scan, writer, env) {
			continue
		}
		if localAI {
			b.startAIWorker(ctx, env)
		} else if env.EventType == ws.EventAIReplyRequested {
			b.dispatch(ctx, env)
		} else {
			b.deliverRealtime(scan, env)
		}
	}
}

func (b *Bus) claim(ctx context.Context, row *model.IMOutbox) (kafkaOutboxEnvelope, bool) {
	now := time.Now()
	claim := dueOutbox(b.db.WithContext(ctx), now).
		Where("event_id = ? AND attempts = ?", row.EventID, row.Attempts)
	if row.Attempts >= b.maxAttempts() {
		if err := claim.Updates(map[string]any{"status": "DEAD", "lease_until": nil, "updated_at": now}).Error; err != nil {
			logger.L().Warn("outbox dead-letter update failed", zap.String("eventId", row.EventID))
		}
		return kafkaOutboxEnvelope{}, false
	}
	attempts := row.Attempts + 1
	res := claim.Updates(map[string]any{
		"status":      "PROCESSING",
		"attempts":    attempts,
		"lease_until": now.Add(b.outboxLeaseDuration(row.EventType)),
		"updated_at":  now,
	})
	if res.Error != nil && ctx.Err() == nil {
		logger.L().Warn("outbox claim failed", zap.String("eventId", row.EventID))
	}
	if res.Error != nil || res.RowsAffected == 0 {
		return kafkaOutboxEnvelope{}, false
	}
	return kafkaOutboxEnvelope{
		EventID:     row.EventID,
		AggregateID: row.AggregateID,
		EventType:   row.EventType,
		PayloadJSON: row.PayloadJSON,
		Attempts:    attempts,
	}, true
}

func (b *Bus) deliveryContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(b.workerCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (b *Bus) deliverRealtime(ctx context.Context, env kafkaOutboxEnvelope) {
	b.finishDelivery(env, b.processRealtimeEnvelope(ctx, env))
}

func (b *Bus) dispatch(ctx context.Context, env kafkaOutboxEnvelope) {
	if env.EventType != ws.EventAIReplyRequested {
		b.deliverRealtime(ctx, env)
		return
	}
	// Kafka 消费或发布失败后的本地回退均先取得名额，再启动协程。
	select {
	case b.aiSem <- struct{}{}:
		b.startAIWorker(ctx, env)
	case <-ctx.Done():
	case <-b.workerCtx.Done():
	}
}

// startAIWorker 接管调用者已取得的一个名额。派生方自身始终在 wg 中。
func (b *Bus) startAIWorker(ctx context.Context, env kafkaOutboxEnvelope) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer func() { <-b.aiSem }()
		worker, cancel := b.deliveryContext(ctx)
		defer cancel()
		err := b.handleAIReplyRequested(worker, env)
		if err != nil && errors.Is(err, context.Canceled) && worker.Err() != nil {
			// 停机时留下 PROCESSING，租期结束后由下一轮扫描恢复。
			return
		}
		b.finishDelivery(env, err)
	}()
}

// 仅允许当前尝试写回结果，过期消费者不能结束下一次尝试。
func (b *Bus) finishDelivery(env kafkaOutboxEnvelope, deliveryErr error) {
	if b.db == nil || env.Attempts <= 0 || env.EventID == "" {
		return
	}
	now := time.Now()
	values := map[string]any{"status": "DONE", "lease_until": nil, "updated_at": now}
	if deliveryErr != nil {
		values["status"] = "PENDING"
		if env.Attempts >= b.maxAttempts() {
			values["status"] = "DEAD"
		}
		values["next_retry_at"] = now.Add(2 * time.Second)
		logger.L().Warn("outbox delivery failed", zap.String("eventId", env.EventID), zap.Int("attempts", env.Attempts))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := b.db.WithContext(ctx).Model(&model.IMOutbox{}).
		Where("event_id = ? AND status = ? AND attempts = ?", env.EventID, "PROCESSING", env.Attempts).
		Updates(values).Error
	if err != nil {
		logger.L().Warn("outbox result update failed", zap.String("eventId", env.EventID))
	}
}
