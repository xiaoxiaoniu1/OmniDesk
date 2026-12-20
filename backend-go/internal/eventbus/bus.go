package eventbus

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/segmentio/kafka-go"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	defaultTopicRealtime = "omnidesk.im.realtime"
	defaultTopicAIReply  = "omnidesk.ai.reply"
	defaultConsumerGroup = "omnidesk-backend-go"
	aiWorkerConcurrency  = 32
)

type kafkaOutboxEnvelope struct {
	EventID     string `json:"event_id"`
	AggregateID string `json:"aggregate_id"`
	EventType   string `json:"event_type"`
	PayloadJSON string `json:"payload_json"`
	Attempts    int    `json:"attempts"`
}

// Bus 实现事务发件箱（im_outbox）轮询 + 即时唤醒 + Kafka 双模事件总线（实现 port.OutboxPublisher）。
// 当 Kafka 启用且 Broker 可达时经由 Kafka Topic 异步解耦投递；当本地开发未启 Kafka 或单元测试时无缝降级为内存协程直投。
type Bus struct {
	cfg    *config.Config
	db     *gorm.DB
	rdb    *redis.Client
	locks  *redislock.Manager
	signer *kodo.Signer

	depMu        sync.RWMutex
	realtimePort port.RealtimePort
	faqPort      port.FAQPort
	aiEngine     port.AiEnginePort
	promptReader port.PromptReader
	evalRecorder port.EvalTraceRecorder
	handoffPort  port.IMHandoffPort

	notifyCh chan []string
	aiSem    chan struct{}

	kafkaActive atomic.Bool
	kafkaWriter *kafka.Writer
	readers     []*kafka.Reader

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	wg          sync.WaitGroup
}

var _ port.OutboxPublisher = (*Bus)(nil)

// NewBus 创建事务 Outbox + Kafka 双模事件总线。
func NewBus(
	cfg *config.Config,
	db *gorm.DB,
	rdb *redis.Client,
	signer *kodo.Signer,
	realtimePort port.RealtimePort,
	faqPort port.FAQPort,
	aiEngine port.AiEnginePort,
	promptReader port.PromptReader,
	evalRecorder port.EvalTraceRecorder,
) *Bus {
	if signer == nil && cfg != nil {
		signer = kodo.NewSigner(cfg.Kodo)
	} else if signer == nil {
		signer = kodo.NewSigner(config.KodoConfig{})
	}
	return &Bus{
		cfg:          cfg,
		db:           db,
		rdb:          rdb,
		locks:        redislock.New(rdb),
		signer:       signer,
		realtimePort: realtimePort,
		faqPort:      faqPort,
		aiEngine:     aiEngine,
		promptReader: promptReader,
		evalRecorder: evalRecorder,
		notifyCh:     make(chan []string, 512),
		aiSem:        make(chan struct{}, aiWorkerConcurrency),
	}
}

func (b *Bus) SetRealtimePort(rt port.RealtimePort) {
	b.depMu.Lock()
	b.realtimePort = rt
	b.depMu.Unlock()
}

func (b *Bus) SetFAQPort(fp port.FAQPort) {
	b.depMu.Lock()
	b.faqPort = fp
	b.depMu.Unlock()
}

func (b *Bus) SetAiEnginePort(ae port.AiEnginePort) {
	b.depMu.Lock()
	b.aiEngine = ae
	b.depMu.Unlock()
}

func (b *Bus) SetPromptReader(pr port.PromptReader) {
	b.depMu.Lock()
	b.promptReader = pr
	b.depMu.Unlock()
}

func (b *Bus) SetEvalTraceRecorder(rec port.EvalTraceRecorder) {
	b.depMu.Lock()
	b.evalRecorder = rec
	b.depMu.Unlock()
}

func (b *Bus) SetHandoffPort(hp port.IMHandoffPort) {
	b.depMu.Lock()
	b.handoffPort = hp
	b.depMu.Unlock()
}

func (b *Bus) getDeps() (port.RealtimePort, port.FAQPort, port.AiEnginePort, port.PromptReader, port.EvalTraceRecorder, port.IMHandoffPort) {
	b.depMu.RLock()
	defer b.depMu.RUnlock()
	return b.realtimePort, b.faqPort, b.aiEngine, b.promptReader, b.evalRecorder, b.handoffPort
}

// Notify 在业务事务提交后即时唤醒 Outbox 投递协程，消除轮询等待延迟。
func (b *Bus) Notify(eventIDs ...string) {
	if len(eventIDs) == 0 {
		return
	}
	cp := make([]string, 0, len(eventIDs))
	for _, id := range eventIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			cp = append(cp, trimmed)
		}
	}
	if len(cp) == 0 {
		return
	}
	select {
	case b.notifyCh <- cp:
	default:
		// 通知通道满时由高频定时轮询兜底拉取，绝不阻塞业务请求协程
	}
}

// Start 启动 Kafka 探测/消费者组（若启用且可达）以及 Outbox 轮询与即时唤醒主循环。
func (b *Bus) Start(parent context.Context) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if b.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	b.cancel = cancel

	b.initKafkaIfReachable(ctx)

	b.wg.Add(1)
	go b.outboxLoop(ctx)
}

// Stop 优雅停止 Outbox 轮询、等待在途 AI 回复任务收尾并关闭 Kafka 读写连接。
func (b *Bus) Stop() {
	b.lifecycleMu.Lock()
	cancel := b.cancel
	b.cancel = nil
	b.lifecycleMu.Unlock()

	if cancel != nil {
		cancel()
	}
	b.wg.Wait()

	for _, r := range b.readers {
		_ = r.Close()
	}
	b.readers = nil
	if b.kafkaWriter != nil {
		_ = b.kafkaWriter.Close()
		b.kafkaWriter = nil
	}
	b.kafkaActive.Store(false)
}

// Close 等价于 Stop，满足标准 io.Closer 接口。
func (b *Bus) Close() error {
	b.Stop()
	return nil
}

func (b *Bus) pollInterval() time.Duration {
	ms := 300
	if b.cfg != nil && b.cfg.IM.OutboxPollMillis > 0 {
		ms = b.cfg.IM.OutboxPollMillis
	}
	return time.Duration(ms) * time.Millisecond
}

func (b *Bus) batchSize() int {
	if b.cfg != nil && b.cfg.IM.OutboxBatchSize > 0 {
		return b.cfg.IM.OutboxBatchSize
	}
	return 20
}

func (b *Bus) maxAttempts() int {
	if b.cfg != nil && b.cfg.IM.OutboxMaxAttempts > 0 {
		return b.cfg.IM.OutboxMaxAttempts
	}
	return 10
}

func (b *Bus) outboxLeaseDuration(eventType string) time.Duration {
	if eventType == ws.EventAIReplyRequested {
		sec := 120
		if b.cfg != nil && b.cfg.IM.ReplyLeaseSeconds > 0 {
			sec = b.cfg.IM.ReplyLeaseSeconds
		}
		return time.Duration(sec) * time.Second
	}
	sec := 30
	if b.cfg != nil && b.cfg.IM.OutboxLeaseSeconds > 0 {
		sec = b.cfg.IM.OutboxLeaseSeconds
	}
	return time.Duration(sec) * time.Second
}

func (b *Bus) topicRealtime() string {
	if b.cfg != nil && strings.TrimSpace(b.cfg.Kafka.TopicRealtime) != "" {
		return strings.TrimSpace(b.cfg.Kafka.TopicRealtime)
	}
	return defaultTopicRealtime
}

func (b *Bus) topicAIReply() string {
	if b.cfg != nil && strings.TrimSpace(b.cfg.Kafka.TopicAIReply) != "" {
		return strings.TrimSpace(b.cfg.Kafka.TopicAIReply)
	}
	return defaultTopicAIReply
}

func (b *Bus) consumerGroup() string {
	if b.cfg != nil && strings.TrimSpace(b.cfg.Kafka.ConsumerGroup) != "" {
		return strings.TrimSpace(b.cfg.Kafka.ConsumerGroup)
	}
	return defaultConsumerGroup
}

func (b *Bus) initKafkaIfReachable(ctx context.Context) {
	if b.cfg == nil || !b.cfg.Kafka.Enabled || len(b.cfg.Kafka.Brokers) == 0 {
		return
	}
	var brokers []string
	for _, br := range b.cfg.Kafka.Brokers {
		if trimmed := strings.TrimSpace(br); trimmed != "" {
			brokers = append(brokers, trimmed)
		}
	}
	if len(brokers) == 0 {
		return
	}

	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	conn, err := kafka.DialContext(probeCtx, "tcp", brokers[0])
	cancel()
	if err != nil {
		logger.L().Warn("kafka broker unreachable, falling back to direct local outbox dispatch",
			zap.Strings("brokers", brokers),
			zap.Error(err),
		)
		return
	}
	_ = conn.Close()

	b.kafkaWriter = &kafka.Writer{
		Addr:                   kafka.TCP(brokers...),
		Balancer:               &kafka.Hash{},
		AllowAutoTopicCreation: true,
		BatchTimeout:           10 * time.Millisecond,
		WriteTimeout:           3 * time.Second,
	}

	rtReader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:  brokers,
		GroupID:  b.consumerGroup() + "-realtime",
		Topic:    b.topicRealtime(),
		MinBytes: 1,
		MaxBytes: 10e6,
		MaxWait:  150 * time.Millisecond,
	})
	aiReader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:  brokers,
		GroupID:  b.consumerGroup() + "-ai-reply",
		Topic:    b.topicAIReply(),
		MinBytes: 1,
		MaxBytes: 10e6,
		MaxWait:  150 * time.Millisecond,
	})
	b.readers = []*kafka.Reader{rtReader, aiReader}
	b.kafkaActive.Store(true)

	b.wg.Add(2)
	go b.runKafkaConsumer(ctx, rtReader, false)
	go b.runKafkaConsumer(ctx, aiReader, true)

	logger.L().Info("kafka eventbus initialized",
		zap.Strings("brokers", brokers),
		zap.String("topicRealtime", b.topicRealtime()),
		zap.String("topicAIReply", b.topicAIReply()),
	)
}

func (b *Bus) outboxLoop(ctx context.Context) {
	defer b.wg.Done()
	ticker := time.NewTicker(b.pollInterval())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case idsBatch := <-b.notifyCh:
			b.claimAndDispatchByIDs(ctx, idsBatch)
		case <-ticker.C:
			b.DrainOnce(ctx)
		}
	}
}

// DrainOnce 扫描并处理一批当前到期的 im_outbox 事件。
func (b *Bus) DrainOnce(ctx context.Context) {
	if b.db == nil || ctx.Err() != nil {
		return
	}
	now := time.Now()
	var dueRows []model.IMOutbox
	err := b.db.WithContext(ctx).
		Where("status IN ? AND next_retry_at <= ? AND (lease_until IS NULL OR lease_until < ?)",
			[]string{"PENDING", "PROCESSING"}, now, now).
		Order("id ASC").
		Limit(b.batchSize()).
		Find(&dueRows).Error
	if err != nil || len(dueRows) == 0 {
		return
	}
	for _, row := range dueRows {
		if ctx.Err() != nil {
			return
		}
		b.claimAndRouteRow(ctx, row)
	}
}

func (b *Bus) claimAndDispatchByIDs(ctx context.Context, eventIDs []string) {
	if b.db == nil || len(eventIDs) == 0 || ctx.Err() != nil {
		return
	}
	var rows []model.IMOutbox
	if err := b.db.WithContext(ctx).
		Where("event_id IN ?", eventIDs).
		Order("id ASC").
		Find(&rows).Error; err != nil {
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		b.claimAndRouteRow(ctx, row)
	}
}

func (b *Bus) claimAndRouteRow(ctx context.Context, row model.IMOutbox) {
	if row.Status == "DONE" || row.Status == "DEAD" {
		return
	}
	now := time.Now()
	maxAtt := b.maxAttempts()
	if row.Attempts >= maxAtt {
		_ = b.db.WithContext(ctx).Model(&model.IMOutbox{}).
			Where("event_id = ? AND status IN ? AND attempts = ? AND (lease_until IS NULL OR lease_until < ?)",
				row.EventID, []string{"PENDING", "PROCESSING"}, row.Attempts, now).
			Updates(map[string]any{
				"status":      "DEAD",
				"lease_until": nil,
				"updated_at":  now,
			}).Error
		return
	}

	leaseDur := b.outboxLeaseDuration(row.EventType)
	newAttempts := row.Attempts + 1
	res := b.db.WithContext(ctx).Model(&model.IMOutbox{}).
		Where("event_id = ? AND status IN ? AND attempts = ? AND (lease_until IS NULL OR lease_until < ?)",
			row.EventID, []string{"PENDING", "PROCESSING"}, row.Attempts, now).
		Updates(map[string]any{
			"status":      "PROCESSING",
			"attempts":    newAttempts,
			"lease_until": now.Add(leaseDur),
			"updated_at":  now,
		})
	if res.Error != nil || res.RowsAffected == 0 {
		return
	}

	env := kafkaOutboxEnvelope{
		EventID:     row.EventID,
		AggregateID: row.AggregateID,
		EventType:   row.EventType,
		PayloadJSON: row.PayloadJSON,
		Attempts:    newAttempts,
	}

	// 若 Kafka 处于激活态，优先投递至对应 Topic；若发布报错自动降级本地直投
	if b.kafkaActive.Load() && b.kafkaWriter != nil {
		topic := b.topicRealtime()
		if row.EventType == ws.EventAIReplyRequested {
			topic = b.topicAIReply()
		}
		rawBytes, _ := json.Marshal(env)
		pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := b.kafkaWriter.WriteMessages(pubCtx, kafka.Message{
			Topic: topic,
			Key:   []byte(row.AggregateID),
			Value: rawBytes,
		})
		cancel()
		if err == nil {
			return
		}
		logger.L().Warn("kafka write failed, falling back to local dispatch",
			zap.String("eventId", row.EventID),
			zap.String("topic", topic),
			zap.Error(err),
		)
	}

	b.dispatchLocal(ctx, env)
}

func (b *Bus) dispatchLocal(ctx context.Context, env kafkaOutboxEnvelope) {
	if env.EventType == ws.EventAIReplyRequested {
		b.spawnAIWorker(ctx, env)
		return
	}
	if err := b.processRealtimeEnvelope(ctx, env); err != nil {
		b.markRetryOrDead(context.Background(), env.EventID, env.Attempts)
		return
	}
	b.markDone(context.Background(), env.EventID, env.Attempts)
}

func (b *Bus) spawnAIWorker(ctx context.Context, env kafkaOutboxEnvelope) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		select {
		case b.aiSem <- struct{}{}:
			defer func() { <-b.aiSem }()
		case <-ctx.Done():
			return
		}

		if err := b.handleAIReplyRequested(ctx, env); err != nil {
			if !errors.Is(err, context.Canceled) {
				logger.L().Warn("ai.reply.requested handler failed, scheduling retry",
					zap.String("eventId", env.EventID),
					zap.Int("attempts", env.Attempts),
					zap.Error(err),
				)
				b.markRetryOrDead(context.Background(), env.EventID, env.Attempts)
			}
			return
		}
		b.markDone(context.Background(), env.EventID, env.Attempts)
	}()
}

func (b *Bus) runKafkaConsumer(ctx context.Context, reader *kafka.Reader, isAIReply bool) {
	defer b.wg.Done()
	for {
		msg, err := reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			var netErr net.Error
			if errors.As(err, &netErr) || strings.Contains(err.Error(), "EOF") {
				time.Sleep(300 * time.Millisecond)
			} else {
				time.Sleep(500 * time.Millisecond)
			}
			continue
		}

		var env kafkaOutboxEnvelope
		if json.Unmarshal(msg.Value, &env) != nil || env.EventID == "" {
			_ = reader.CommitMessages(ctx, msg)
			continue
		}

		// 幂等检查：若该 Outbox 事件已在 DB 标记 DONE 或 DEAD，直接提交位移跳过
		var current model.IMOutbox
		if err := b.db.WithContext(ctx).Where("event_id = ?", env.EventID).First(&current).Error; err == nil {
			if current.Status == "DONE" || current.Status == "DEAD" {
				_ = reader.CommitMessages(ctx, msg)
				continue
			}
			if env.Attempts == 0 {
				env.Attempts = current.Attempts
			}
		}

		if isAIReply {
			b.spawnAIWorker(ctx, env)
		} else {
			if err := b.processRealtimeEnvelope(ctx, env); err != nil {
				b.markRetryOrDead(context.Background(), env.EventID, env.Attempts)
			} else {
				b.markDone(context.Background(), env.EventID, env.Attempts)
			}
		}
		_ = reader.CommitMessages(ctx, msg)
	}
}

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
	rt, _, _, _, _, _ := b.getDeps()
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

func (b *Bus) markDone(ctx context.Context, eventID string, attempts int) {
	if b.db == nil || eventID == "" {
		return
	}
	q := b.db.WithContext(ctx).Model(&model.IMOutbox{}).Where("event_id = ? AND status = ?", eventID, "PROCESSING")
	if attempts > 0 {
		q = q.Where("attempts = ?", attempts)
	}
	_ = q.Updates(map[string]any{
		"status":      "DONE",
		"lease_until": nil,
		"updated_at":  time.Now(),
	}).Error
}

func (b *Bus) markRetryOrDead(ctx context.Context, eventID string, attempts int) {
	if b.db == nil || eventID == "" {
		return
	}
	now := time.Now()
	nextStatus := "PENDING"
	if attempts >= b.maxAttempts() {
		nextStatus = "DEAD"
	}
	q := b.db.WithContext(ctx).Model(&model.IMOutbox{}).Where("event_id = ? AND status = ?", eventID, "PROCESSING")
	if attempts > 0 {
		q = q.Where("attempts = ?", attempts)
	}
	_ = q.Updates(map[string]any{
		"status":        nextStatus,
		"next_retry_at": now.Add(2 * time.Second),
		"lease_until":   nil,
		"updated_at":    now,
	}).Error
}
