package auth

import (
	"context"
	"crypto/tls"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/config"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/errcode"
	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/pkg/logger"
	"go.uber.org/zap"
)

// MailSenderFunc 定义邮件发送抽象，便于生产走 465 SSL SMTP、开发无密码自动降级及单测注入。
type MailSenderFunc func(ctx context.Context, toEmail, subject, body string) error

// newDefaultMailSender 创建默认 SMTP SSL 发信器；当 SMTPPass 为空时在开发/测试环境安全跳过外发。
func newDefaultMailSender(cfg config.AdminAuthConfig) MailSenderFunc {
	return func(ctx context.Context, toEmail, subject, body string) error {
		// 1. 开发/测试环境未配置 SMTP 授权码时安全降级，保留已写入 Redis 的验证码
		if strings.TrimSpace(cfg.SMTPPass) == "" {
			logger.L().Info("SMTPPass 未配置，开发/测试环境跳过外发验证码邮件",
				zap.String("email", logger.MaskEmail(toEmail)),
			)
			return nil
		}

		// 2. 校验发信主机与发件人配置
		host := strings.TrimSpace(cfg.SMTPHost)
		from := strings.TrimSpace(cfg.MailFrom)
		if from == "" {
			from = strings.TrimSpace(cfg.SMTPUser)
		}
		if host == "" || from == "" {
			logger.L().Warn("邮件服务未配置完整，无法发送登录验证码",
				zap.String("email", logger.MaskEmail(toEmail)),
			)
			return errcode.Internal("邮件服务未配置，暂时无法发送验证码")
		}

		port := cfg.SMTPPort
		if port <= 0 {
			port = 465
		}
		addr := net.JoinHostPort(host, strconv.Itoa(port))

		// 3. 建立 SSL/TLS SMTP 连接（465 走直连隐式 TLS，其余端口支持 STARTTLS）
		if err := sendSMTPMail(ctx, addr, host, port, strings.TrimSpace(cfg.SMTPUser), cfg.SMTPPass, from, toEmail, subject, body); err != nil {
			// 日志不输出底层错误全文，防止 SMTP 异常回显包含验证码的邮件正文
			logger.L().Warn("发送登录验证码邮件失败",
				zap.String("email", logger.MaskEmail(toEmail)),
			)
			return errcode.Internal("验证码邮件发送失败，请稍后重试")
		}

		logger.L().Info("登录验证码邮件已提交",
			zap.String("email", logger.MaskEmail(toEmail)),
		)
		return nil
	}
}

func sendSMTPMail(ctx context.Context, addr, host string, port int, user, pass, from, to, subject, body string) error {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tlsCfg := &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	}

	var client *smtp.Client
	if port == 465 {
		rawConn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		_ = rawConn.SetDeadline(time.Now().Add(10 * time.Second))
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return err
		}
		c, err := smtp.NewClient(tlsConn, host)
		if err != nil {
			_ = tlsConn.Close()
			return err
		}
		client = c
	} else {
		rawConn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		_ = rawConn.SetDeadline(time.Now().Add(10 * time.Second))
		c, err := smtp.NewClient(rawConn, host)
		if err != nil {
			_ = rawConn.Close()
			return err
		}
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsCfg); err != nil {
				_ = c.Close()
				return err
			}
		}
		client = c
	}
	defer func() { _ = client.Close() }()

	if user != "" {
		if err := client.Auth(smtp.PlainAuth("", user, pass, host)); err != nil {
			return err
		}
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	wc, err := client.Data()
	if err != nil {
		return err
	}
	encodedSubject := mime.BEncoding.Encode("UTF-8", subject)
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s\r\n",
		from, to, encodedSubject, body)
	if _, err := wc.Write([]byte(msg)); err != nil {
		_ = wc.Close()
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return client.Quit()
}

func formatCodeTTL(ttlSeconds int) string {
	if ttlSeconds >= 60 && ttlSeconds%60 == 0 {
		return fmt.Sprintf("%d 分钟", ttlSeconds/60)
	}
	return fmt.Sprintf("%d 秒", ttlSeconds)
}
