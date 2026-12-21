package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/app"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/ws"
	"google.golang.org/grpc/test/bufconn"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func benchmarkApp(t *testing.T) *app.Application {
	t.Helper()
	// 使用文件型 WAL 计入事务落盘时间，允许会话和配置查询复用不同连接。
	dsn := filepath.Join(t.TempDir(), "bench.db") + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatal(err)
	}

	mr := miniredis.NewMiniRedis()
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{
		Dialer: func(context.Context, string, string) (net.Conn, error) { return mr.Dial() },
	})
	t.Cleanup(func() { _ = rdb.Close() })
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Kafka.Enabled = false
	cfg.IM.LocalReplyEnabled = false
	cfg.IM.SendPermitsPerSecond = 10000
	a, err := app.New(cfg, db, rdb, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Shutdown(context.Background()) })
	return a
}

// 优先使用回环网络。禁止绑定端口时通过内存连接执行同一套 HTTP 和 WebSocket 协议。
func testServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if errors.Is(err, os.ErrPermission) {
		lis = bufconn.Listen(1 << 20)
	} else if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: lis, Config: &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}}
	srv.Start()
	t.Cleanup(srv.Close)
	if mem, ok := lis.(*bufconn.Listener); ok {
		srv.Client().Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return mem.DialContext(ctx) }
	}
	srv.Client().Timeout = 5 * time.Second
	return srv
}

func requestData[T any](t *testing.T, srv *httptest.Server, method, path, token, body string) T {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var result struct {
		Code string
		Data T
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK || result.Code != "0000" {
		t.Fatalf("%s: http=%d code=%s", path, resp.StatusCode, result.Code)
	}
	return result.Data
}

func openConversation(t *testing.T, a *app.Application) (*websocket.Conn, string) {
	t.Helper()
	api := testServer(t, a.Router)
	gateway := testServer(t, a.WSServer.Handler())
	login := requestData[struct {
		Token string `json:"access_token"`
	}](t, api, "POST", "/api/client/login/account", "", `{"username":"bench_ws_user","password":"Password123!"}`)
	conv := requestData[imservice.ConversationDTO](t, api, "GET", "/api/client/im/conversation", login.Token, "")
	ticket := requestData[imservice.WsTicketDTO](t, api, "POST", "/api/client/im/ws-ticket", login.Token, "")
	if conv.ConversationID == "" || ticket.Ticket == "" {
		t.Fatal("missing conversation or ticket")
	}

	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, NetDialContext: gateway.Client().Transport.(*http.Transport).DialContext}
	endpoint := "ws" + strings.TrimPrefix(gateway.URL, "http") + "/ws/im?ticket=" + url.QueryEscape(ticket.Ticket)
	conn, resp, err := dialer.DialContext(t.Context(), endpoint, nil)
	if resp != nil {
		resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("websocket handshake failed: %T", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, conv.ConversationID
}

func TestWebSocketAndOutboxEndToEndLatencyBenchmark(t *testing.T) {
	a := benchmarkApp(t)
	conn, convID := openConversation(t, a)
	created := a.DB.Model(&model.IMOutbox{}).Where("aggregate_id = ? AND event_type = ?", convID, ws.EventMessageCreated)
	var initial int64
	if err := created.Count(&initial).Error; err != nil {
		t.Fatal(err)
	}
	const total = 200
	rtts := make([]time.Duration, total)
	start := time.Now()
	for i := range total {
		id := fmt.Sprintf("req_%d", i)
		frame := ws.EventEnvelope{
			Type: ws.EventMessageSend, RequestID: id, ConversationID: convID,
			Payload: map[string]any{"client_msg_id": fmt.Sprintf("cmsg_bench_%08d", i), "content": fmt.Sprintf("压测消息正文 #%d", i)},
		}
		sent := time.Now()
		deadline := sent.Add(3 * time.Second)
		if err := conn.SetWriteDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteJSON(frame); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		for {
			var event ws.EventEnvelope
			if err := conn.ReadJSON(&event); err != nil {
				t.Fatalf("read %d: %v", i, err)
			}
			if event.Type == ws.EventError {
				t.Fatalf("error frame for request %d", i)
			}
			if event.Type == ws.EventMessageAccepted && event.RequestID == id {
				rtts[i] = time.Since(sent)
				break
			}
		}
	}
	elapsed := time.Since(start)
	var messages, events int64
	if err := a.DB.Model(&model.IMMessage{}).Where("conversation_id = ? AND sender_type = ?", convID, "CUSTOMER").Count(&messages).Error; err != nil {
		t.Fatal(err)
	}
	if err := created.Count(&events).Error; err != nil {
		t.Fatal(err)
	}
	if messages != total || events-initial != total {
		t.Fatalf("messages=%d outbox events=%d", messages, events)
	}
	slices.Sort(rtts)
	pct := func(p int) time.Duration { return rtts[(len(rtts)-1)*p/100] }
	t.Logf("WebSocket + SQLite WAL + Outbox (%s) msgs=%d P50=%v P95=%v P99=%v throughput=%.0f msg/s",
		conn.RemoteAddr().Network(), total, pct(50), pct(95), pct(99), total/elapsed.Seconds())
}
