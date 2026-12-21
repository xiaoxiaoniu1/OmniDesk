package ws

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
)

const (
	sendQueueCapacity    = 256
	commandQueueCapacity = 64
	maxSyncPages         = 20
	writeWaitDuration    = 10 * time.Second
)

type outboundFrame struct {
	data       []byte
	closeAfter bool
}

type pendingSyncItem struct {
	seq   int64
	frame []byte
}

type syncBuffer struct {
	overflow bool
	pending  []pendingSyncItem
}

// Connection 表示一条已完成票据鉴权与协议升级的 WebSocket 连接。
type Connection struct {
	sessionID       string
	leaseToken      string
	actorType       string
	actorID         string
	authRef         string
	authExpiresAtMs int64

	wsMu     sync.Mutex
	ws       *websocket.Conn
	cfg      *config.Config
	registry *Registry
	commands CommandHandler

	// 多个生产者只向队列发送。关闭连接时仅取消生命周期上下文，避免并发 send/close。
	ctx         context.Context
	cancel      context.CancelFunc
	sendCh      chan outboundFrame
	cmdCh       chan []byte
	closed      atomic.Bool
	draining    bool // 仅由命令协程读写
	authUntilMs atomic.Int64

	routeMu      sync.Mutex
	routeJSON    string
	unregistered bool

	// 令牌桶限流（保护写库命令 message.send / faq.select / staff.note.add）
	rateMu         sync.Mutex
	tokens         float64
	maxTokens      float64
	refillPerSec   float64
	lastRefillTime time.Time

	// 会话级断线同步缓冲
	syncMu             sync.Mutex
	syncing            map[string]*syncBuffer
	maxPendingSyncEvts int
}

func newConnection(
	wsConn *websocket.Conn,
	ticket *ConsumedTicket,
	cfg *config.Config,
	registry *Registry,
	commands CommandHandler,
) *Connection {
	permits := 12
	if cfg != nil && cfg.IM.SendPermitsPerSecond > 0 {
		permits = cfg.IM.SendPermitsPerSecond
	}
	maxPending := 200
	if cfg != nil && cfg.IM.MaxPendingSyncEvents > 0 {
		maxPending = cfg.IM.MaxPendingSyncEvents
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Connection{
		ctx:                ctx,
		cancel:             cancel,
		sessionID:          ids.NewID(),
		leaseToken:         ids.NewID(),
		actorType:          ticket.ActorType,
		actorID:            ticket.ActorID,
		authRef:            ticket.AuthRef,
		authExpiresAtMs:    ticket.AuthExpiresAtMs,
		ws:                 wsConn,
		cfg:                cfg,
		registry:           registry,
		commands:           commands,
		sendCh:             make(chan outboundFrame, sendQueueCapacity),
		cmdCh:              make(chan []byte, commandQueueCapacity),
		tokens:             float64(permits),
		maxTokens:          float64(permits),
		refillPerSec:       float64(permits),
		lastRefillTime:     time.Now(),
		syncing:            make(map[string]*syncBuffer),
		maxPendingSyncEvts: maxPending,
	}
}

func (c *Connection) SessionID() string      { return c.sessionID }
func (c *Connection) LeaseToken() string     { return c.leaseToken }
func (c *Connection) ActorType() string      { return c.actorType }
func (c *Connection) ActorID() string        { return c.actorID }
func (c *Connection) AuthRef() string        { return c.authRef }
func (c *Connection) AuthExpiresAtMs() int64 { return c.authExpiresAtMs }

// Close 先中断套接字与在途命令，再用独立的短超时清理路由。
func (c *Connection) Close() {
	if c.closeLocalOnly() && c.registry != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c.registry.Unregister(ctx, c)
	}
}

func (c *Connection) attachSocket(wsConn *websocket.Conn) bool {
	c.wsMu.Lock()
	if c.closed.Load() {
		c.wsMu.Unlock()
		if wsConn != nil {
			_ = wsConn.Close()
		}
		return false
	}
	c.ws = wsConn
	c.wsMu.Unlock()
	return true
}

func (c *Connection) closeLocalOnly() bool {
	if !c.closed.CompareAndSwap(false, true) {
		return false
	}
	c.cancel()
	c.wsMu.Lock()
	wsConn := c.ws
	c.wsMu.Unlock()
	if wsConn != nil {
		_ = wsConn.Close()
	}
	return true
}

// Send 拷贝调用方持有的帧，内部新建的帧则直接转交写泵。
func (c *Connection) Send(frame []byte) {
	c.send(bytes.Clone(frame))
}

func (c *Connection) send(frame []byte) {
	if !c.enqueue(outboundFrame{data: frame}) {
		c.closeSlowClient()
	}
}

// enqueue 只做非阻塞入队，缓冲满时由调用方在释放同步锁后关闭连接。
func (c *Connection) enqueue(frame outboundFrame) bool {
	if len(frame.data) == 0 || c.closed.Load() {
		return true
	}
	select {
	case c.sendCh <- frame:
		return true
	default:
		return false
	}
}

func (c *Connection) closeSlowClient() {
	logger.L().Info("ws slow client send buffer full, closing connection",
		zap.String("actorType", c.actorType), zap.String("actorId", c.actorID))
	c.Close()
}

// TryAcquireSend 使用令牌桶算法限制该连接的写库命令速率。
func (c *Connection) TryAcquireSend() bool {
	c.rateMu.Lock()
	defer c.rateMu.Unlock()

	now := time.Now()
	elapsed := now.Sub(c.lastRefillTime).Seconds()
	if elapsed > 0 {
		c.tokens = math.Min(c.maxTokens, c.tokens+elapsed*c.refillPerSec)
		c.lastRefillTime = now
	}
	if c.tokens < 1.0 {
		return false
	}
	c.tokens -= 1.0
	return true
}

// BeginSync 打开指定会话的同步缓冲，确保读库补齐期间到达的新消息不乱序或丢失。
func (c *Connection) BeginSync(conversationID string) {
	c.syncMu.Lock()
	c.syncing[conversationID] = &syncBuffer{}
	c.syncMu.Unlock()
}

// CancelSync 异常中止同步时移除该会话的同步缓冲。
func (c *Connection) CancelSync(conversationID string) {
	c.syncMu.Lock()
	delete(c.syncing, conversationID)
	c.syncMu.Unlock()
}

// Offer 在同步期间暂存增量，调用者返回后可复用 frame。
func (c *Connection) Offer(conversationID string, frame []byte) {
	c.offer(conversationID, bytes.Clone(frame))
}

func (c *Connection) offer(conversationID string, frame []byte) {
	if len(frame) == 0 || c.closed.Load() {
		return
	}
	c.syncMu.Lock()
	if conversationID == "" && len(c.syncing) > 0 {
		// PushToCustomer 的流式帧只在信封中携带会话号。
		var env struct {
			ID string `json:"conversation_id"`
		}
		_ = json.Unmarshal(frame, &env)
		conversationID = env.ID
	}
	buf := c.syncing[conversationID]
	if buf == nil {
		c.syncMu.Unlock()
		c.send(frame)
		return
	}
	overflow := buf.append(frame, c.maxPendingSyncEvts)
	c.syncMu.Unlock()
	if overflow {
		c.send(BuildError("", conversationID, errcode.CodeIllegalParameter, "同步缓冲已满，请重新同步").Marshal())
	}
}

// append 仅在首次溢出时返回 true。流式草稿由最终落库消息补齐。
func (buf *syncBuffer) append(frame []byte, limit int) bool {
	if buf.overflow {
		return false
	}
	kind, seq, hasSeq := extractFrameTypeAndSeq(frame)
	if kind == EventAIMessageDelta {
		return false
	}
	if len(buf.pending) >= limit {
		buf.overflow = true
		buf.pending = nil
		return true
	}
	if !hasSeq {
		seq = math.MaxInt64
	}
	buf.pending = append(buf.pending, pendingSyncItem{seq: seq, frame: frame})
	return false
}

func (buf *syncBuffer) after(watermark int64) []pendingSyncItem {
	slices.SortStableFunc(buf.pending, func(a, b pendingSyncItem) int {
		return cmp.Compare(a.seq, b.seq)
	})
	for i := range buf.pending {
		if buf.pending[i].seq > watermark {
			return buf.pending[i:]
		}
	}
	return nil
}

// FinishSync 取出水位以上的有序增量；同序号和无序号的帧保持到达顺序。
func (c *Connection) FinishSync(conversationID string, watermark int64) ([][]byte, bool) {
	c.syncMu.Lock()
	buf := c.syncing[conversationID]
	delete(c.syncing, conversationID)
	c.syncMu.Unlock()
	if buf == nil || buf.overflow {
		return nil, false
	}
	items := buf.after(watermark)
	ready := make([][]byte, len(items))
	for i := range items {
		ready[i] = items[i].frame
	}
	return ready, true
}

// completeSync 把增量和完成帧一起排入写队列后才允许新帧直投，避免实时帧插队。
func (c *Connection) completeSync(convID string, watermark int64, complete []byte) {
	c.syncMu.Lock()
	buf := c.syncing[convID]
	delete(c.syncing, convID)
	ok := true
	if buf != nil && !buf.overflow {
		for _, item := range buf.after(watermark) {
			if !c.enqueue(outboundFrame{data: item.frame}) {
				ok = false
				break
			}
		}
		ok = ok && c.enqueue(outboundFrame{data: complete})
	}
	c.syncMu.Unlock()
	if !ok {
		c.closeSlowClient()
	}
}

func extractFrameTypeAndSeq(frame []byte) (string, int64, bool) {
	var parsed struct {
		Type    string `json:"type"`
		Payload struct {
			Seq *int64 `json:"seq"`
		} `json:"payload"`
	}
	if json.Unmarshal(frame, &parsed) != nil {
		return "", 0, false
	}
	if parsed.Payload.Seq != nil {
		return parsed.Type, *parsed.Payload.Seq, true
	}
	return parsed.Type, 0, false
}

func (c *Connection) maxFrameBytes() int {
	if c.cfg != nil && c.cfg.IM.MaxFrameBytes > 0 {
		return c.cfg.IM.MaxFrameBytes
	}
	return 65536
}

func (c *Connection) readerIdleDuration() time.Duration {
	sec := 60
	if c.cfg != nil && c.cfg.IM.ReaderIdleSeconds > 0 {
		sec = c.cfg.IM.ReaderIdleSeconds
	}
	return time.Duration(sec) * time.Second
}

func (c *Connection) writerIdleDuration() time.Duration {
	sec := 20
	if c.cfg != nil && c.cfg.IM.WriterIdleSeconds > 0 {
		sec = c.cfg.IM.WriterIdleSeconds
	}
	return time.Duration(sec) * time.Second
}

func (c *Connection) historyPageSize() int {
	size := 50
	if c.cfg != nil && c.cfg.IM.HistoryPageSize > 0 {
		size = c.cfg.IM.HistoryPageSize
	}
	return min(size, 100)
}

// Serve 启动单连接上的写泵、串行命令处理协程与读泵。
func (c *Connection) Serve() {
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		c.writePump()
	}()
	go func() {
		defer workers.Done()
		c.commandLoop()
	}()
	c.readPump()
	workers.Wait()
}

func (c *Connection) readPump() {
	defer c.Close()

	maxBytes := c.maxFrameBytes()
	c.ws.SetReadLimit(int64(maxBytes) + 1024)
	readerIdle := c.readerIdleDuration()
	_ = c.ws.SetReadDeadline(time.Now().Add(readerIdle))
	c.ws.SetPongHandler(func(string) error {
		_ = c.ws.SetReadDeadline(time.Now().Add(readerIdle))
		if c.registry != nil {
			ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
			c.registry.RefreshRoute(ctx, c)
			cancel()
		}
		return nil
	})

	for {
		msgType, data, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(readerIdle))
		if msgType != websocket.TextMessage {
			continue
		}
		if len(data) > maxBytes {
			c.send(BuildError("", "", errcode.CodeIllegalParameter, "消息过长").Marshal())
			continue
		}
		select {
		case <-c.ctx.Done():
			return
		case c.cmdCh <- data:
		default:
			c.send(BuildError("", "", errcode.CodeUnError, "服务繁忙").Marshal())
		}
	}
}

func (c *Connection) writePump() {
	pingTicker := time.NewTicker(c.writerIdleDuration())
	defer pingTicker.Stop()
	defer c.Close()
	for {
		select {
		case <-c.ctx.Done():
			return
		case frame := <-c.sendCh:
			if c.write(websocket.TextMessage, frame.data) != nil || frame.closeAfter {
				return
			}
		case <-pingTicker.C:
			if !c.heartbeat() || c.write(websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}

func (c *Connection) write(kind int, data []byte) error {
	if err := c.ws.SetWriteDeadline(time.Now().Add(writeWaitDuration)); err != nil {
		return err
	}
	return c.ws.WriteMessage(kind, data)
}

func (c *Connection) heartbeat() bool {
	if c.registry == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	if !c.registry.IsAuthenticated(ctx, c) {
		return false
	}
	c.registry.RefreshRoute(ctx, c)
	return true
}

func (c *Connection) commandLoop() {
	for !c.draining {
		select {
		case <-c.ctx.Done():
			return
		case raw := <-c.cmdCh:
			if c.ctx.Err() != nil {
				return
			}
			c.handleCommand(raw)
		}
	}
}
