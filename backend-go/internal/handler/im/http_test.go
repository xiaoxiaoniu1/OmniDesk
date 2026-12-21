package im_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	imhandler "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/handler/im"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/port"
	imservice "github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/service/im"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/testutil"
)

func TestIMHTTPContract(t *testing.T) {
	env := testutil.NewEnv(t)
	verifier := &e2eAuthVerifier{
		customers: map[string]*port.CustomerIdentity{"buyer": {UserID: "buyer"}, "other": {UserID: "other"}},
		admins:    map[string]*port.AdminIdentity{"staff": {UserID: "staff"}},
	}
	b := imservice.NewBundle(nil, env.DB, env.RDB, nil, verifier, nil, nil, nil, nil, nil)
	r := gin.New()
	imhandler.NewHandlerFromBundle(verifier, b).RegisterRoutes(r)
	request := func(method, path, actor, body string, status int, code string) json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if actor != "" {
			req.Header.Set("Authorization", "Bearer "+actor)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		if w.Code != status || len(fields) != 3 || string(fields["code"]) != `"`+code+`"` || fields["msg"] == nil || fields["data"] == nil {
			t.Fatalf("%s %s returned status=%d code=%s", method, path, w.Code, fields["code"])
		}
		if code != "0000" && string(fields["data"]) != "null" {
			t.Fatal("non-null error payload")
		}
		return fields["data"]
	}
	if len(r.Routes()) != 27 {
		t.Fatalf("got %d IM routes", len(r.Routes()))
	}
	for _, route := range r.Routes() {
		request(route.Method, route.Path, "", "", http.StatusUnauthorized, "B0002")
	}
	const client = "/api/client/im"
	const admin = "/api/admin/im"
	var conv imservice.ConversationDTO
	if err := json.Unmarshal(request("GET", client+"/conversation", "buyer", "", 200, "0000"), &conv); err != nil || conv.LastSeq != 1 || conv.SessionKind != "AGENT" {
		t.Fatalf("open chat: %v", err)
	}
	cpath := client + "/conversations/" + conv.ConversationID
	apath := admin + "/conversations/" + conv.ConversationID
	request("GET", cpath+"/messages", "other", "", 403, "B0004")
	request("GET", apath+"/messages", "staff", "", 403, "B0004")
	request("GET", cpath+"/messages?before_seq=abc", "buyer", "", 200, "B0001")
	request("GET", admin+"/conversations", "buyer", "", 401, "B0002")
	request("POST", client+"/messages/unknown/faq-feedback", "buyer", "{}", 200, "B0001")
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(request("GET", cpath+"/messages", "buyer", "", 200, "0000"), &msgs); err != nil || len(msgs) != 1 {
		t.Fatalf("welcome: %v", err)
	}
	for k, want := range map[string]string{"attachments": "[]", "sources": "[]", "client_msg_id": "null", "source_generation_id": "null", "message_type": `"WELCOME"`, "seq": "1"} {
		if string(msgs[0][k]) != want {
			t.Errorf("unexpected %s", k)
		}
	}
	if raw := request("GET", cpath+"/messages?before_seq=1", "buyer", "", 200, "0000"); string(raw) != "[]" {
		t.Error("empty history must be []")
	}
	request("POST", cpath+"/attachments", "buyer", `{"name":"a","mime":"image/jpeg","size":0}`, 200, "B0001")
	grant := request("POST", cpath+"/attachments", "buyer", `{"name":"a","mime":"image/jpeg","size":17}`, 200, "0000")
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(grant, &raw); err != nil || len(raw) != 4 || raw["id"] == nil || raw["uploadUrl"] == nil || raw["key"] == nil || raw["token"] == nil {
		t.Fatal("upload grant fields changed")
	}
	request("POST", cpath+"/transfer", "buyer", "", 200, "0000")
	request("POST", apath+"/claim", "staff", "", 200, "0000")
	request("POST", apath+"/transfer", "staff", "{", 200, "B0001")
	var queued imservice.AdminConversationDTO
	if err := json.Unmarshal(request("POST", apath+"/transfer", "staff", "", 200, "0000"), &queued); err != nil || queued.Mode != imservice.ModeQueueing || queued.AssignedStaffID != nil {
		t.Fatalf("empty body requeue: %v", err)
	}
	request("POST", apath+"/close", "staff", "", 403, "B0004")
	request("POST", apath+"/claim", "staff", "", 200, "0000")
	request("POST", apath+"/close", "staff", "", 200, "0000")
	for _, path := range []string{"/consultations", "/sessions", "/ai-sessions"} {
		var entries []map[string]any
		if err := json.Unmarshal(request("GET", admin+path, "staff", "", 200, "0000"), &entries); err != nil || len(entries) != 1 || entries[0]["consultation_id"] != conv.ConversationID {
			t.Fatalf("%s directory: %v", path, err)
		}
	}
}

func TestIMHTTPHistoryDefaults(t *testing.T) {
	env := testutil.NewEnv(t)
	v := &e2eAuthVerifier{customers: map[string]*port.CustomerIdentity{"c": {UserID: "c"}}, admins: map[string]*port.AdminIdentity{"s": {UserID: "s"}}}
	b := imservice.NewBundle(nil, env.DB, env.RDB, nil, v, nil, nil, nil, nil, nil)
	r := gin.New()
	imhandler.NewHandlerFromBundle(v, b).RegisterRoutes(r)
	c, err := b.Chat.OpenForCustomer(t.Context(), "c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Handoff.CustomerTransfer(t.Context(), "c", c.ConversationID); err != nil {
		t.Fatal(err)
	}
	for i := range 52 {
		if _, err = b.Chat.SendMessage(t.Context(), port.ActorCustomer, "c", c.ConversationID, fmt.Sprintf("client_%03d", i), "历史消息", nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		side, actor string
		size        int
	}{{"client", "c", 30}, {"admin", "s", 50}} {
		path := "/api/" + tc.side + "/im/conversations/" + c.ConversationID + "/messages?limit=invalid"
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.actor)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var result struct {
			Data []imservice.MessageDTO `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Data) != tc.size || result.Data[0].Seq != int64(55-tc.size) || result.Data[tc.size-1].Seq != 54 {
			t.Fatalf("%s history: length=%d err=%v", tc.side, len(result.Data), err)
		}
	}
}
