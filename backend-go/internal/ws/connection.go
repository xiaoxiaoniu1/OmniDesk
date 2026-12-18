package ws

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/ids"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	"go.uber.org/zap"
)

const (
	sendQueueCapacity    = 256
	commandQueueCapacity = 64
	maxSyncPages         = 20
	writeWaitDuration    = 10 * time.Second
)

var (
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	bizIDPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type pendingSyncItem struct {
	seq   int64
	order int
	frame []byte
}

type syncBuffer struct {
	overflow bool
	nextOrd  int
	pending  []pendingSyncItem
}

type inboundCommand struct {
	Type           string          `json:"type"`
	RequestID      string          `json:"request_id"`
	ConversationID string          `json:"conversation_id"`
	Payload        json.RawMessage `json:"payload"`
}

// Connection 表示一条已完成票据鉴权与协议升级的 WebSocket 连接。
type Connection struct {
	sessionID       string
	leaseToken      string
	actorType       string
	actorID         string
	authRef         string
	authExpiresAtMs int64

	ws       *websocket.Conn
	cfg      *config.Config
	registry *Registry
	commands CommandHandler

	sendCh    chan []byte
	cmdCh     chan []byte
	closeCh   chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool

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
	now := time.Now()
	return &Connection{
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
		sendCh:             make(chan []byte, sendQueueCapacity),
		cmdCh:              make(chan []byte, commandQueueCapacity),
		closeCh:            make(chan struct{}),
		tokens:             float64(permits),
		maxTokens:          float64(permits),
		refillPerSec:       float64(permits),
		lastRefillTime:     now,
		syncing:            make(map[string]*syncBuffer),
		maxPendingSyncEvts: maxPending,
	}
}

func (c *Connection) SessionID() string     { return c.sessionID }
func (c *Connection) LeaseToken() string    { return c.leaseToken }
func (c *Connection) ActorType() string     { return c.actorType }
func (c *Connection) ActorID() string       { return c.actorID }
func (c *Connection) AuthRef() string       { return c.authRef }
func (c *Connection) AuthExpiresAtMs() int64 { return c.authExpiresAtMs }

// Close 幂等关闭连接、停止读写协程并清理在线路由。
func (c *Connection) Close() {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		close(c.closeCh)
		_ = c.ws.Close()
		if c.registry != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			c.registry.Unregister(ctx, c)
		}
	})
}

func (c *Connection) closeLocalOnly() {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		close(c.closeCh)
		_ = c.ws.Close()
	})
}

// Send 将 JSON 帧压入有界待写通道；若慢消费者写缓冲满则主动断开，依靠客户端重连按 seq 补齐。
func (c *Connection) Send(frame []byte) {
	if len(frame) == 0 || c.closed.Load() {
		return
	}
	select {
	case <-c.closeCh:
		return
	case c.sendCh <- frame:
	default:
		logger.L().Info("ws slow client send buffer full, closing connection",
			zap.String("actorType", c.actorType),
			zap.String("actorId", c.actorID),
		)
		c.Close()
	}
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

// Offer 投递实时事件；若该会话正在同步则暂存带序号的事件，待历史补齐后按 seq 有序刷出。
func (c *Connection) Offer(conversationID string, frame []byte) {
	if len(frame) == 0 || c.closed.Load() {
		return
	}
	if conversationID == "" {
		c.Send(frame)
		return
	}

	c.syncMu.Lock()
	buf := c.syncing[conversationID]
	if buf == nil {
		c.syncMu.Unlock()
		c.Send(frame)
		return
	}
	if buf.overflow {
		c.syncMu.Unlock()
		return
	}

	evType, seq, hasSeq := extractFrameTypeAndSeq(frame)
	if evType == EventAIMessageDelta {
		// 同步期间跳过临时流式分片，等待最终落库消息
		c.syncMu.Unlock()
		return
	}
	itemSeq := seq
	if !hasSeq {
		itemSeq = math.MaxInt64
	}
	buf.nextOrd++
	buf.pending = append(buf.pending, pendingSyncItem{
		seq:   itemSeq,
		order: buf.nextOrd,
		frame: frame,
	})
	if len(buf.pending) <= c.maxPendingSyncEvts {
		c.syncMu.Unlock()
		return
	}

	// 同步缓冲溢出：终止本轮同步并提示客户端重新发起 conversation.sync
	buf.overflow = true
	buf.pending = nil
	c.syncMu.Unlock()

	c.Send(BuildError("", conversationID, errcode.CodeIllegalParameter, "同步缓冲已满，请重新同步").Marshal())
}

// FinishSync 结束指定会话同步并返回所有 seq > watermark 的增量实时帧；若缓冲曾溢出则返回 ok=false。
func (c *Connection) FinishSync(conversationID string, watermark int64) ([][]byte, bool) {
	c.syncMu.Lock()
	buf := c.syncing[conversationID]
	delete(c.syncing, conversationID)
	c.syncMu.Unlock()

	if buf == nil || buf.overflow {
		return nil, false
	}
	sort.Slice(buf.pending, func(i, j int) bool {
		if buf.pending[i].seq != buf.pending[j].seq {
			return buf.pending[i].seq < buf.pending[j].seq
		}
		return buf.pending[i].order < buf.pending[j].order
	})
	ready := make([][]byte, 0, len(buf.pending))
	for _, item := range buf.pending {
		if item.seq > watermark {
			ready = append(ready, item.frame)
		}
	}
	return ready, true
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
	if size < 1 {
		return 1
	}
	if size > 100 {
		return 100
	}
	return size
}

// Serve 启动单连接上的写泵、串行命令处理协程与读泵。
func (c *Connection) Serve() {
	go c.writePump()
	go c.commandLoop()
	c.readPump()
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
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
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
			c.Send(BuildError("", "", errcode.CodeIllegalParameter, "消息过长").Marshal())
			continue
		}
		select {
		case <-c.closeCh:
			return
		case c.cmdCh <- data:
		default:
			c.Send(BuildError("", "", errcode.CodeUnError, "服务繁忙").Marshal())
		}
	}
}

func (c *Connection) writePump() {
	pingTicker := time.NewTicker(c.writerIdleDuration())
	defer func() {
		pingTicker.Stop()
		c.Close()
	}()

	for {
		select {
		case <-c.closeCh:
			return
		case frame := <-c.sendCh:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWaitDuration))
			if err := c.ws.WriteMessage(websocket.TextMessage, frame); err != nil {
				return
			}
		case <-pingTicker.C:
			if c.registry != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				ok := c.registry.IsAuthenticated(ctx, c)
				if ok {
					c.registry.RefreshRoute(ctx, c)
				}
				cancel()
				if !ok {
					return
				}
			}
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWaitDuration))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *Connection) commandLoop() {
	for {
		select {
		case <-c.closeCh:
			return
		case raw := <-c.cmdCh:
			c.handleCommand(raw)
		}
	}
}

func (c *Connection) handleCommand(raw []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var cmd inboundCommand
	if err := json.Unmarshal(raw, &cmd); err != nil {
		c.Send(BuildError("", "", errcode.CodeIllegalParameter, "消息格式不正确").Marshal())
		return
	}

	reqID := strings.TrimSpace(cmd.RequestID)
	convID := strings.TrimSpace(cmd.ConversationID)
	if !requestIDPattern.MatchString(reqID) {
		c.Send(BuildError(reqID, convID, errcode.CodeIllegalParameter, "请求编号不合法").Marshal())
		return
	}
	if !bizIDPattern.MatchString(convID) {
		c.Send(BuildError(reqID, convID, errcode.CodeIllegalParameter, "会话不存在").Marshal())
		return
	}
	if c.registry != nil && !c.registry.IsAuthenticated(ctx, c) {
		c.writeErrorAndMaybeClose(reqID, convID, errcode.Unauthorized("登录已失效"))
		return
	}
	if c.commands == nil {
		c.Send(BuildError(reqID, convID, errcode.CodeUnError, "服务未就绪").Marshal())
		return
	}

	var err error
	switch cmd.Type {
	case EventMessageSend:
		err = c.handleMessageSend(ctx, reqID, convID, cmd.Payload)
	case EventFAQSelect:
		err = c.handleFAQSelect(ctx, reqID, convID, cmd.Payload)
	case EventStaffNoteAdd:
		err = c.handleStaffNoteAdd(ctx, reqID, convID, cmd.Payload)
	case EventConversationSync:
		err = c.handleConversationSync(ctx, reqID, convID, cmd.Payload)
	case EventConversationRead:
		err = c.handleConversationRead(ctx, reqID, convID, cmd.Payload)
	case EventMessageDeliveryAck:
		err = c.handleDeliveryAck(ctx, reqID, convID, cmd.Payload)
	default:
		err = errcode.IllegalParam("不认识的命令")
	}

	if err != nil {
		c.writeErrorAndMaybeClose(reqID, convID, err)
	}
}

func (c *Connection) writeErrorAndMaybeClose(reqID, convID string, err error) {
	var bizErr *errcode.BizError
	if errors.As(err, &bizErr) {
		c.Send(BuildError(reqID, convID, bizErr.Code, bizErr.Msg).Marshal())
		if bizErr.HTTPStatus == 401 || bizErr.Code == errcode.CodeUnauthorized {
			// 等待错误帧刷出后关闭连接
			time.AfterFunc(30*time.Millisecond, c.Close)
		}
		return
	}
	logger.L().Warn("ws command unhandled error",
		zap.String("actorType", c.actorType),
		zap.String("actorId", c.actorID),
		zap.Error(err),
	)
	c.Send(BuildError(reqID, convID, errcode.CodeUnError, "系统异常").Marshal())
}

func (c *Connection) handleMessageSend(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	if !c.TryAcquireSend() {
		return errcode.IllegalParam("发送过于频繁")
	}
	var p struct {
		ClientMsgID   string   `json:"client_msg_id"`
		Content       string   `json:"content"`
		AttachmentIDs []string `json:"attachment_ids"`
	}
	if len(rawPayload) > 0 {
		if err := json.Unmarshal(rawPayload, &p); err != nil {
			return errcode.IllegalParam("消息格式不正确")
		}
	}
	msg, err := c.commands.SendMessage(ctx, c.actorType, c.actorID, convID, p.ClientMsgID, p.Content, p.AttachmentIDs)
	if err != nil {
		return err
	}
	c.Send(BuildMessageAccepted(reqID, *msg).Marshal())
	return nil
}

func (c *Connection) handleFAQSelect(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	if c.actorType != port.ActorCustomer {
		return errcode.Forbidden("没有会话权限")
	}
	if !c.TryAcquireSend() {
		return errcode.IllegalParam("发送过于频繁")
	}
	var p struct {
		ClientMsgID string `json:"client_msg_id"`
		FAQID       string `json:"faq_id"`
	}
	if len(rawPayload) > 0 {
		if err := json.Unmarshal(rawPayload, &p); err != nil {
			return errcode.IllegalParam("消息格式不正确")
		}
	}
	msg, err := c.commands.SelectFAQ(ctx, c.actorType, c.actorID, convID, p.ClientMsgID, p.FAQID)
	if err != nil {
		return err
	}
	c.Send(BuildMessageAccepted(reqID, *msg).Marshal())
	return nil
}

func (c *Connection) handleStaffNoteAdd(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	if c.actorType != port.ActorStaff {
		return errcode.Forbidden("没有备注权限")
	}
	if !c.TryAcquireSend() {
		return errcode.IllegalParam("发送过于频繁")
	}
	var p struct {
		Content string `json:"content"`
	}
	if len(rawPayload) > 0 {
		if err := json.Unmarshal(rawPayload, &p); err != nil {
			return errcode.IllegalParam("消息格式不正确")
		}
	}
	note, err := c.commands.AddNote(ctx, c.actorID, convID, p.Content, c.sessionID)
	if err != nil {
		return err
	}
	env := BuildStaffNoteCreated(*note).WithNewEventID()
	env.RequestID = reqID
	c.Send(env.Marshal())
	return nil
}

func (c *Connection) handleConversationSync(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	var p struct {
		LastReceivedSeq *int64 `json:"last_received_seq"`
	}
	if len(rawPayload) > 0 {
		if err := json.Unmarshal(rawPayload, &p); err != nil {
			return errcode.IllegalParam("同步序号不合法")
		}
	}
	if p.LastReceivedSeq == nil {
		return errcode.IllegalParam("同步序号不合法")
	}
	cursor := *p.LastReceivedSeq

	c.BeginSync(convID)
	watermark := cursor
	hasMore := false
	pageSize := c.historyPageSize()

	for page := 0; page < maxSyncPages; page++ {
		batch, err := c.commands.Sync(ctx, c.actorType, c.actorID, convID, cursor, pageSize)
		if err != nil {
			c.CancelSync(convID)
			return err
		}
		watermark = batch.Watermark
		if len(batch.Messages) == 0 {
			hasMore = false
			break
		}
		for _, msg := range batch.Messages {
			c.Send(BuildMessageCreated(msg).WithNewEventID().Marshal())
			cursor = msg.Seq
		}
		if cursor >= watermark || len(batch.Messages) < pageSize {
			hasMore = false
			break
		}
		hasMore = true
	}

	syncedSeq := watermark
	if hasMore {
		syncedSeq = cursor
	}
	extra, ok := c.FinishSync(convID, watermark)
	if !ok {
		return nil
	}
	for _, frame := range extra {
		c.Send(frame)
	}
	c.Send(BuildSyncComplete(reqID, convID, watermark, syncedSeq, hasMore).Marshal())
	return nil
}

func (c *Connection) handleConversationRead(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	var p struct {
		ReadSeq *int64 `json:"read_seq"`
	}
	if len(rawPayload) > 0 {
		if err := json.Unmarshal(rawPayload, &p); err != nil {
			return errcode.IllegalParam("已读序号不合法")
		}
	}
	if p.ReadSeq == nil {
		return errcode.IllegalParam("已读序号不合法")
	}
	seq, err := c.commands.MarkRead(ctx, c.actorType, c.actorID, convID, *p.ReadSeq)
	if err != nil {
		return err
	}
	c.Send(BuildCursor(EventConversationRead, reqID, convID, "read_seq", seq, c.actorType).Marshal())
	return nil
}

func (c *Connection) handleDeliveryAck(ctx context.Context, reqID, convID string, rawPayload json.RawMessage) error {
	var p struct {
		DeliveredSeq *int64 `json:"delivered_seq"`
	}
	if len(rawPayload) > 0 {
		if err := json.Unmarshal(rawPayload, &p); err != nil {
			return errcode.IllegalParam("送达序号不合法")
		}
	}
	if p.DeliveredSeq == nil {
		return errcode.IllegalParam("送达序号不合法")
	}
	seq, err := c.commands.AckDelivered(ctx, c.sessionID, c.actorType, c.actorID, convID, *p.DeliveredSeq)
	if err != nil {
		return err
	}
	c.Send(BuildCursor(EventMessageDelivery, reqID, convID, "delivered_seq", seq, c.actorType).Marshal())
	return nil
}
