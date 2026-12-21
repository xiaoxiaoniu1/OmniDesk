package eventbus

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/segmentio/kafka-go"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/redislock"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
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

	depMu sync.RWMutex
	deps  dependencies

	notifyCh chan []string
	aiSem    chan struct{}

	kafkaWriter atomic.Pointer[kafka.Writer]
	readers     []*kafka.Reader

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	workerCtx   context.Context
	stopWorkers context.CancelFunc
}

type dependencies struct {
	realtimePort port.RealtimePort
	faqPort      port.FAQPort
	aiEngine     port.AiEnginePort
	promptReader port.PromptReader
	evalRecorder port.EvalTraceRecorder
	handoffPort  port.IMHandoffPort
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
	workerCtx, stopWorkers := context.WithCancel(context.Background())
	return &Bus{
		cfg:    cfg,
		db:     db,
		rdb:    rdb,
		locks:  redislock.New(rdb),
		signer: signer,
		deps: dependencies{
			realtimePort: realtimePort,
			faqPort:      faqPort,
			aiEngine:     aiEngine,
			promptReader: promptReader,
			evalRecorder: evalRecorder,
		},
		workerCtx:   workerCtx,
		stopWorkers: stopWorkers,
		notifyCh:    make(chan []string, 512),
		aiSem:       make(chan struct{}, aiWorkerConcurrency),
	}
}

func (b *Bus) SetRealtimePort(rt port.RealtimePort) {
	b.depMu.Lock()
	b.deps.realtimePort = rt
	b.depMu.Unlock()
}

func (b *Bus) SetFAQPort(fp port.FAQPort) {
	b.depMu.Lock()
	b.deps.faqPort = fp
	b.depMu.Unlock()
}

func (b *Bus) SetAiEnginePort(ae port.AiEnginePort) {
	b.depMu.Lock()
	b.deps.aiEngine = ae
	b.depMu.Unlock()
}

func (b *Bus) SetPromptReader(pr port.PromptReader) {
	b.depMu.Lock()
	b.deps.promptReader = pr
	b.depMu.Unlock()
}

func (b *Bus) SetEvalTraceRecorder(rec port.EvalTraceRecorder) {
	b.depMu.Lock()
	b.deps.evalRecorder = rec
	b.depMu.Unlock()
}

func (b *Bus) SetHandoffPort(hp port.IMHandoffPort) {
	b.depMu.Lock()
	b.deps.handoffPort = hp
	b.depMu.Unlock()
}

func (b *Bus) getDeps() dependencies {
	b.depMu.RLock()
	defer b.depMu.RUnlock()
	return b.deps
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
	// Start 和手动 DrainOnce 的根任务必须与 Wait 互斥。循环内部只派生子任务，不拿此锁。
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
	}
	b.stopWorkers()
	b.wg.Wait()
	for _, r := range b.readers {
		_ = r.Close()
	}
	b.readers = nil
	if writer := b.kafkaWriter.Swap(nil); writer != nil {
		_ = writer.Close()
	}
	b.workerCtx, b.stopWorkers = context.WithCancel(context.Background())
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

func (b *Bus) outboxLoop(ctx context.Context) {
	defer b.wg.Done()
	ticker := time.NewTicker(b.pollInterval())
	defer ticker.Stop()

	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case idsBatch := <-b.notifyCh:
			b.claimAndDispatchByIDs(ctx, idsBatch)
		case <-ticker.C:
			b.claimAndDispatchByIDs(ctx, nil)
		}
	}
}
