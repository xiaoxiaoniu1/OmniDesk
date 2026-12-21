package eventbus

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"go.uber.org/zap"
)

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

	b.kafkaWriter.Store(&kafka.Writer{
		Addr:                   kafka.TCP(brokers...),
		Balancer:               &kafka.Hash{},
		AllowAutoTopicCreation: true,
		BatchTimeout:           10 * time.Millisecond,
		WriteTimeout:           3 * time.Second,
	})
	startReader := func(suffix, topic string) {
		reader := kafka.NewReader(kafka.ReaderConfig{
			Brokers:  brokers,
			GroupID:  b.consumerGroup() + suffix,
			Topic:    topic,
			MinBytes: 1,
			MaxBytes: 10e6,
			MaxWait:  150 * time.Millisecond,
		})
		b.readers = append(b.readers, reader)
		b.wg.Add(1)
		go b.runKafkaConsumer(ctx, reader)
	}
	startReader("-realtime", b.topicRealtime())
	startReader("-ai-reply", b.topicAIReply())
	logger.L().Info("kafka eventbus initialized",
		zap.Strings("brokers", brokers),
		zap.String("topicRealtime", b.topicRealtime()),
		zap.String("topicAIReply", b.topicAIReply()),
	)
}

func (b *Bus) publish(ctx context.Context, writer *kafka.Writer, env kafkaOutboxEnvelope) bool {
	topic := b.topicRealtime()
	if env.EventType == ws.EventAIReplyRequested {
		topic = b.topicAIReply()
	}
	payload, _ := json.Marshal(env)
	timeout, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := writer.WriteMessages(timeout, kafka.Message{
		Topic: topic,
		Key:   []byte(env.AggregateID),
		Value: payload,
	})
	if err != nil {
		logger.L().Warn("kafka write failed, falling back to local dispatch",
			zap.String("eventId", env.EventID), zap.String("topic", topic), zap.Error(err))
	}
	return err == nil
}

func (b *Bus) runKafkaConsumer(ctx context.Context, reader *kafka.Reader) {
	defer b.wg.Done()
	for ctx.Err() == nil {
		msg, err := reader.FetchMessage(ctx)
		if err != nil {
			var netErr net.Error
			delay := 500 * time.Millisecond
			if errors.As(err, &netErr) || strings.Contains(err.Error(), "EOF") {
				delay = 300 * time.Millisecond
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
				continue
			}
		}
		if env, ok := b.currentEnvelope(ctx, msg.Value); ok {
			b.dispatch(ctx, env)
		}
		// 数据库租约独立于 Kafka 位移。未能确认或完成的尝试仍由租约到期扫描恢复。
		if err := reader.CommitMessages(ctx, msg); err != nil && ctx.Err() == nil {
			logger.L().Warn("kafka commit failed", zap.Error(err))
		}
	}
}

// 旧 Kafka 消息可能在租约回收后才到达。仅当前 PROCESSING 尝试可以产生副作用。
func (b *Bus) currentEnvelope(ctx context.Context, raw []byte) (kafkaOutboxEnvelope, bool) {
	var env kafkaOutboxEnvelope
	if json.Unmarshal(raw, &env) != nil || env.EventID == "" || b.db == nil {
		return env, false
	}
	var row model.IMOutbox
	err := b.db.WithContext(ctx).Select("status", "attempts").
		Where("event_id = ?", env.EventID).Take(&row).Error
	if err != nil || row.Status != "PROCESSING" {
		return env, false
	}
	if env.Attempts == 0 {
		env.Attempts = row.Attempts
	}
	return env, row.Attempts == env.Attempts
}
