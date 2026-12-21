package kodo_test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/kodo"
)

func TestUploadAndDownload(t *testing.T) {
	cfg := config.KodoConfig{Enabled: true, AccessKey: "ak", SecretKey: "test", Domain: " cdn.example.org/ ", Region: "NA0"}
	s := kodo.NewSigner(cfg)
	if !s.Enabled() || s.UploadURL() != "https://up-na0.qiniup.com" {
		t.Fatal("invalid upload configuration")
	}
	verify := func(raw, token string) {
		t.Helper()
		mac := hmac.New(sha1.New, []byte(cfg.SecretKey))
		mac.Write([]byte(raw))
		if token != "ak:"+base64.URLEncoding.EncodeToString(mac.Sum(nil)) {
			t.Fatal("invalid signature")
		}
	}
	before := time.Now()
	const key = "images/a b?#.png"
	parts := strings.Split(s.UploadToken(key, 1024, 0), ":")
	if len(parts) != 3 {
		t.Fatal("invalid token format")
	}
	verify(parts[2], strings.Join(parts[:2], ":"))
	policy, err := base64.URLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Scope                string
		FsizeLimit, Deadline int64
	}
	if err := json.Unmarshal(policy, &body); err != nil {
		t.Fatal(err)
	}
	if body.Scope != "zhinengkefu:"+key || body.FsizeLimit != 1024 || body.Deadline < before.Add(15*time.Minute).Unix() || body.Deadline > time.Now().Add(15*time.Minute).Unix() {
		t.Fatal("invalid policy")
	}
	raw, sig, ok := strings.Cut(s.PrivateDownloadURL("/"+key, time.Minute), "&token=")
	if !ok || !strings.HasPrefix(raw, "https://cdn.example.org/images/a%20b%3F%23.png?e=") {
		t.Fatal("invalid private URL")
	}
	verify(raw, sig)
}

func TestLocalFallback(t *testing.T) {
	var s kodo.Signer
	if s.Enabled() || s.UploadToken("a", -1, 0) != "mock-upload-token" || s.PrivateDownloadURL("/a", 0) != "/local-media/a" {
		t.Fatal("invalid local fallback")
	}
}
