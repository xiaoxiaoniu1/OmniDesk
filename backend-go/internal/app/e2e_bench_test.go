package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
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
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func pctDur(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	return d[int(float64(len(d)-1)*p)]
}

func TestWebSocketAndOutboxEndToEndLatencyBenchmark(t *testing.T) {
	// 使用 WAL 模式的临时 SQLite 文件，既支持多连接并发共享同一套表结构，又真实计入磁盘事务落库耗时
	dbFile := filepath.Join(t.TempDir(), "bench_e2e.db")
	db, err := gorm.Open(sqlite.Open(dbFile+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open wal sqlite: %v", err)
	}
	if err := db.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.Kafka.Enabled = false
	cfg.IM.LocalReplyEnabled = false
	cfg.IM.SendPermitsPerSecond = 10000

	application, err := app.New(cfg, db, rdb, nil)
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	defer application.Shutdown(context.Background())

	httpSrv := httptest.NewServer(application.Router)
	defer httpSrv.Close()
	wsSrv := httptest.NewServer(application.WSServer.Handler())
	defer wsSrv.Close()

	// 1. 登录并打开会话、申请一次性 WS Ticket
	loginBody, _ := json.Marshal(map[string]string{"username": "bench_ws_user", "password": "Password123!"})
	resp, err := http.Post(httpSrv.URL+"/api/client/login/account", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatalf("login post: %v", err)
	}
	var loginRes struct {
		Data struct {
			AccessToken string `json:"access_token"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&loginRes)
	_ = resp.Body.Close()
	token := loginRes.Data.AccessToken

	var convWrap struct {
		Data imservice.ConversationDTO `json:"data"`
	}
	reqConv, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/api/client/im/conversation", nil)
	reqConv.Header.Set("Authorization", "Bearer "+token)
	rConv, err := http.DefaultClient.Do(reqConv)
	if err != nil {
		t.Fatalf("open conv: %v", err)
	}
	_ = json.NewDecoder(rConv.Body).Decode(&convWrap)
	_ = rConv.Body.Close()
	convID := convWrap.Data.ConversationID

	var ticketWrap struct {
		Data imservice.WsTicketDTO `json:"data"`
	}
	reqTicket, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/api/client/im/ws-ticket", nil)
	reqTicket.Header.Set("Authorization", "Bearer "+token)
	rTicket, err := http.DefaultClient.Do(reqTicket)
	if err != nil {
		t.Fatalf("ws ticket: %v", err)
	}
	_ = json.NewDecoder(rTicket.Body).Decode(&ticketWrap)
	_ = rTicket.Body.Close()

	// 2. 建立真实 WebSocket 连接并实测 200 条完整事务落库消息（WS send -> GORM Tx 写 im_message + im_outbox -> 32-Shard Registry Ack）
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/ws/im?ticket=" + ticketWrap.Data.Ticket
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.Close()

	const totalMsgs = 200
	var rtts []time.Duration
	batchStart := time.Now()
	for i := 0; i < totalMsgs; i++ {
		reqID := fmt.Sprintf("req_%d", i)
		clientMsgID := fmt.Sprintf("cmsg_bench_%08d", i)
		frame := map[string]any{
			"type":            "message.send",
			"request_id":      reqID,
			"conversation_id": convID,
			"payload": map[string]any{
				"client_msg_id": clientMsgID,
				"content":       fmt.Sprintf("压测消息正文 #%d", i),
			},
		}
		t0 := time.Now()
		if err := conn.WriteJSON(frame); err != nil {
			t.Fatalf("write ws %d: %v", i, err)
		}
		for {
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			var evt map[string]any
			if err := conn.ReadJSON(&evt); err != nil {
				t.Fatalf("read ws %d: %v", i, err)
			}
			if evt["type"] == "error" {
				t.Fatalf("ws returned error frame on msg %d: %v", i, evt)
			}
			if evt["type"] == "message.accepted" && evt["request_id"] == reqID {
				rtts = append(rtts, time.Since(t0))
				break
			}
		}
	}
	batchElapsed := time.Since(batchStart)
	sort.Slice(rtts, func(i, j int) bool { return rtts[i] < rtts[j] })
	t.Logf("[IM WebSocket + WAL Tx + Outbox End-to-End RTT] msgs=%d P50=%v P95=%v P99=%v | SingleConnSerialThroughput=%.0f msg/s",
		totalMsgs, pctDur(rtts, 0.50), pctDur(rtts, 0.95), pctDur(rtts, 0.99),
		float64(totalMsgs)/batchElapsed.Seconds())
}
