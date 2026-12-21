package kodo

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
)

// Signer 生成七牛直传凭证和私有下载链接。
type Signer struct {
	cfg config.KodoConfig
}

func NewSigner(cfg config.KodoConfig) *Signer {
	cfg.Domain = strings.TrimRight(strings.TrimSpace(cfg.Domain), "/")
	return &Signer{cfg: cfg}
}

func (s *Signer) Enabled() bool {
	return s != nil && s.cfg.Enabled && s.cfg.AccessKey != "" && s.cfg.SecretKey != "" && s.cfg.Domain != ""
}

func (s *Signer) Bucket() string {
	return cmp.Or(s.cfg.Bucket, "zhinengkefu")
}

func (s *Signer) UploadURL() string {
	region := strings.ToLower(s.cfg.Region)
	switch region {
	case "z0", "z1", "na0", "as0":
	default:
		region = "z2"
	}
	return "https://up-" + region + ".qiniup.com"
}

// 七牛签名协议要求 HMAC-SHA1 和带填充的 URL 安全 Base64。
func (s *Signer) sign(raw string) string {
	mac := hmac.New(sha1.New, []byte(s.cfg.SecretKey))
	mac.Write([]byte(raw))
	return s.cfg.AccessKey + ":" + base64.URLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Signer) UploadToken(objectKey string, maxBytes int64, ttl time.Duration) string {
	if !s.Enabled() {
		return "mock-upload-token"
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	policy := struct {
		Deadline int64  `json:"deadline"`
		Limit    int64  `json:"fsizeLimit,omitempty"`
		Scope    string `json:"scope"`
	}{time.Now().Add(ttl).Unix(), max(0, maxBytes), s.Bucket() + ":" + objectKey}
	raw, _ := json.Marshal(policy)
	encoded := base64.URLEncoding.EncodeToString(raw)
	return s.sign(encoded) + ":" + encoded
}

func (s *Signer) PrivateDownloadURL(objectKey string, ttl time.Duration) string {
	key := strings.TrimLeft(objectKey, "/")
	if s == nil || s.cfg.Domain == "" {
		return "/local-media/" + key
	}
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}
	domain := s.cfg.Domain
	if !strings.HasPrefix(domain, "http://") && !strings.HasPrefix(domain, "https://") {
		scheme := "https://"
		if s.cfg.AllowHTTP {
			scheme = "http://"
		}
		domain = scheme + domain
	}
	path := (&url.URL{Path: "/" + key}).EscapedPath()
	raw := domain + path + "?e=" + strconv.FormatInt(time.Now().Add(ttl).Unix(), 10)
	if s.cfg.AccessKey == "" || s.cfg.SecretKey == "" {
		return raw
	}
	return raw + "&token=" + s.sign(raw)
}
