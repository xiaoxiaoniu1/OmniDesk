package kodo

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
)

// Signer 封装七牛云 Kodo 直传上传凭证与私有空间签名下载链接生成（零外部 CGO 依赖）。
type Signer struct {
	cfg config.KodoConfig
}

func NewSigner(cfg config.KodoConfig) *Signer {
	return &Signer{cfg: cfg}
}

func (s *Signer) Enabled() bool {
	return s.cfg.Enabled && s.cfg.AccessKey != "" && s.cfg.SecretKey != "" && s.cfg.Domain != ""
}

func (s *Signer) Bucket() string {
	if s.cfg.Bucket == "" {
		return "zhinengkefu"
	}
	return s.cfg.Bucket
}

// UploadURL 根据七牛区域返回浏览器直传上传地址。
func (s *Signer) UploadURL() string {
	switch strings.ToLower(s.cfg.Region) {
	case "z0":
		return "https://up-z0.qiniup.com"
	case "z1":
		return "https://up-z1.qiniup.com"
	case "na0":
		return "https://up-na0.qiniup.com"
	case "as0":
		return "https://up-as0.qiniup.com"
	default:
		return "https://up-z2.qiniup.com"
	}
}

// UploadToken 为指定 objectKey 生成带大小限制的客户端直传凭证。
func (s *Signer) UploadToken(objectKey string, maxBytes int64, ttl time.Duration) string {
	if !s.Enabled() {
		return "mock-upload-token"
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	policy := map[string]any{
		"scope":    fmt.Sprintf("%s:%s", s.Bucket(), objectKey),
		"deadline": time.Now().Add(ttl).Unix(),
	}
	if maxBytes > 0 {
		policy["fsizeLimit"] = maxBytes
	}
	rawPolicy, _ := json.Marshal(policy)
	encodedPolicy := base64.URLEncoding.EncodeToString(rawPolicy)
	mac := hmac.New(sha1.New, []byte(s.cfg.SecretKey))
	_, _ = mac.Write([]byte(encodedPolicy))
	encodedSign := base64.URLEncoding.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s:%s:%s", s.cfg.AccessKey, encodedSign, encodedPolicy)
}

// PrivateDownloadURL 生成私有空间签名访问链接（默认有效期 7 天）。
func (s *Signer) PrivateDownloadURL(objectKey string, ttl time.Duration) string {
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}
	domain := strings.TrimRight(strings.TrimSpace(s.cfg.Domain), "/")
	if domain == "" {
		return "/local-media/" + strings.TrimLeft(objectKey, "/")
	}
	if !strings.HasPrefix(domain, "http://") && !strings.HasPrefix(domain, "https://") {
		if s.cfg.AllowHTTP {
			domain = "http://" + domain
		} else {
			domain = "https://" + domain
		}
	}
	escapedPath := (&url.URL{Path: "/" + strings.TrimLeft(objectKey, "/")}).EscapedPath()
	deadline := time.Now().Add(ttl).Unix()
	rawURL := fmt.Sprintf("%s%s?e=%d", domain, escapedPath, deadline)
	if s.cfg.AccessKey == "" || s.cfg.SecretKey == "" {
		return rawURL
	}
	mac := hmac.New(sha1.New, []byte(s.cfg.SecretKey))
	_, _ = mac.Write([]byte(rawURL))
	sign := base64.URLEncoding.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s&token=%s:%s", rawURL, s.cfg.AccessKey, sign)
}
