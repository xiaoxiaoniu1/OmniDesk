package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	toolv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/tool/v1"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/grpcserver"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func testApplication(t *testing.T) *Application {
	t.Helper()
	env := testutil.NewEnv(t)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Kafka.Enabled = false
	cfg.Server.CrossOrigin = "https://desk.example.org, https://admin.example.org"
	app, err := New(cfg, env.DB, env.RDB, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Shutdown(context.Background()) })
	return app
}

func TestFullApplicationAssemblyAndEndToEndRoutes(t *testing.T) {
	app := testApplication(t)
	request := func(method, path, body, token string, wantStatus int, wantCode string) json.RawMessage {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		app.Router.ServeHTTP(w, req)
		var result struct {
			Code, Msg string
			Data      json.RawMessage
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if w.Code != wantStatus || result.Code != wantCode || result.Msg == "" || result.Data == nil || w.Header().Get("X-Trace-Id") == "" {
			t.Fatalf("%s: status=%d code=%s", path, w.Code, result.Code)
		}
		return result.Data
	}
	health := request("GET", "/healthz", "", "", 200, "0000")
	var service struct{ Status, Service string }
	if err := json.Unmarshal(health, &service); err != nil || service.Status != "UP" || service.Service != "omnidesk-backend-go" {
		t.Fatalf("health: %v %v", service, err)
	}
	request("GET", "/api/currentUser", "", "", 401, "B0002")
	request("GET", "/api/client/im/conversation", "", "expired", 401, "B0002")

	login := request("POST", "/api/client/login/account", `{"username":"e2e_customer","password":"Password123!"}`, "", 200, "0000")
	var session struct {
		Token string `json:"access_token"`
	}
	if err := json.Unmarshal(login, &session); err != nil || session.Token == "" {
		t.Fatal("missing customer token")
	}
	request("GET", "/api/currentUser", "", session.Token, 401, "B0002")
	data := request("GET", "/api/client/im/conversation", "", session.Token, 200, "0000")
	var conversation struct {
		ID string `json:"conversation_id"`
	}
	if err := json.Unmarshal(data, &conversation); err != nil || conversation.ID == "" {
		t.Fatal("missing conversation")
	}
}

func TestNullableUniqueKeys(t *testing.T) {
	db := testutil.NewEnv(t).DB
	messages := []model.IMMessage{{MessageID: "m1", Seq: 1}, {MessageID: "m2", Seq: 2}}
	if err := db.Create(&messages).Error; err != nil {
		t.Fatal(err)
	}
	faqs := []model.FAQItem{{FAQID: "q1", QuestionNorm: "one"}, {FAQID: "q2", QuestionNorm: "two"}}
	if err := db.Create(&faqs).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		table     any
		predicate string
	}{
		{&model.IMMessage{}, "client_msg_id IS NULL AND source_generation_id IS NULL"},
		{&model.FAQItem{}, "source_faq_id IS NULL"},
	} {
		var n int64
		if err := db.Model(tc.table).Where(tc.predicate).Count(&n).Error; err != nil || n != 2 {
			t.Fatalf("%T: NULL rows=%d err=%v", tc.table, n, err)
		}
	}
}

func TestRouterCORSAndPanicRecovery(t *testing.T) {
	r := newRouter(config.ServerConfig{CrossOrigin: "https://desk.example.org, https://admin.example.org"})
	for _, origin := range []string{"https://admin.example.org", "https://desk.example", "https://admin.example.org.evil"} {
		req := httptest.NewRequest(http.MethodOptions, "/healthz", nil)
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		allowed := origin == "https://admin.example.org"
		if w.Code != 204 || (w.Header().Get("Access-Control-Allow-Origin") == origin) != allowed || (w.Header().Get("Access-Control-Allow-Credentials") == "true") != allowed {
			t.Fatalf("invalid preflight for %s", origin)
		}
	}
	r.GET("/panic", func(*gin.Context) { panic("private input") })
	r.GET("/partial", func(c *gin.Context) { c.String(200, "committed"); panic("private input") })
	for path, want := range map[string]string{"/panic": `{"code":"B0003","msg":"服务器内部错误","data":null}`, "/partial": "committed"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Trace-Id", "trace-for-test")
		r.ServeHTTP(w, req)
		if w.Body.String() != want || w.Header().Get("X-Trace-Id") != "trace-for-test" {
			t.Errorf("invalid panic response for %s", path)
		}
	}
}

func TestConfigurationPrecedenceAndIsolation(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "backend-go")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for path, content := range map[string]string{
		"config.yaml": "server:\n  http_port: 0\n  ws_port: 9000\nkafka:\n  enabled: true\n",
		"../.env":     "REDIS_ADDR=project\nSERVER_WS_PORT=9100\nOMNIDESK_TEST_ONLY=private\n",
		".env":        "REDIS_ADDR=local\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SERVER_WS_PORT", "9200")
	t.Setenv("REDIS_ADDR", "")
	t.Setenv("SERVER_HTTP_PORT", "0")
	t.Setenv("KAFKA_BROKERS", "a:1,b:2")
	t.Setenv("KAFKA_ENABLED", "false")
	t.Setenv("SMTP_PASSWORD", "test")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.HTTPPort != 8091 || cfg.Server.WSPort != 9200 || cfg.Redis.Addr != "project" || cfg.Auth.Admin.SMTPPass != "test" || cfg.Kafka.Enabled || !slices.Equal(cfg.Kafka.Brokers, []string{"a:1", "b:2"}) {
		t.Fatal("unexpected configuration precedence")
	}
	if _, ok := os.LookupEnv("OMNIDESK_TEST_ONLY"); ok {
		t.Fatal(".env leaked into process")
	}
	if err := os.Remove("../.env"); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load("config.yaml")
	if err != nil || cfg.Redis.Addr != "local" {
		t.Fatalf("reload: %v", err)
	}
}

func TestStartRollbackAndConcurrentShutdown(t *testing.T) {
	a := testApplication(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.Start(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled start: %v", err)
	}
	var listeners []*bufconn.Listener
	busy := errors.New("port in use")
	fail := true
	listen := func(_ context.Context, network, addr string) (net.Listener, error) {
		if network != "tcp" {
			t.Fatalf("unexpected network %s", network)
		}
		if fail && len(listeners) == 2 {
			return nil, busy
		}
		lis := bufconn.Listen(64 << 10)
		listeners = append(listeners, lis)
		return lis, nil
	}
	checkClosed := func() {
		t.Helper()
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		for _, lis := range listeners {
			if conn, err := lis.DialContext(ctx); err == nil {
				conn.Close()
				t.Fatal("listener still serving")
			} else if ctx.Err() != nil {
				t.Fatal("listener remained open")
			}
		}
	}
	if err := a.start(t.Context(), listen); !errors.Is(err, busy) {
		t.Fatalf("expected bind failure: %v", err)
	}
	checkClosed()
	fail = false
	listeners = nil
	if err := a.start(t.Context(), listen); err != nil {
		t.Fatal(err)
	}
	if err := a.start(t.Context(), listen); err != nil || len(listeners) != 3 {
		t.Fatalf("duplicate start: %v", err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); a.Shutdown(t.Context()) }()
	}
	wg.Wait()
	checkClosed()
	if err := a.Start(t.Context()); err == nil {
		t.Fatal("restarted after shutdown")
	}
	if err := a.RDB.Ping(t.Context()).Err(); err != nil {
		t.Fatalf("borrowed redis closed: %v", err)
	}
}

func TestShutdownCancelsStalledRPC(t *testing.T) {
	entered := make(chan struct{})
	srv := grpcserver.NewGRPCServer(&grpcserver.ToolServer{}, grpc.UnaryInterceptor(func(ctx context.Context, _ any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}))
	lis := bufconn.Listen(1 << 16)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///tools", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := toolv1.NewBusinessToolServiceClient(conn).QueryWorkOrders(ctx, &toolv1.QueryWorkOrdersToolRequest{})
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	deadline, stop := context.WithTimeout(ctx, 25*time.Millisecond)
	defer stop()
	(&Application{GRPCSrv: srv}).Shutdown(deadline)
	if err := <-done; err == nil || ctx.Err() != nil {
		t.Fatalf("stalled rpc not interrupted: %v", err)
	}
}
