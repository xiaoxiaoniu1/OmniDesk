package ids

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"time"
)

// NewID 生成 32 位小写十六进制业务主键（前 12 位毫秒时间戳有序前缀 + 20 位随机熵，利于索引局部性）。
func NewID() string {
	nowMs := uint64(time.Now().UnixMilli())
	var rnd [10]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%012x%s", nowMs&0xffffffffffff, hex.EncodeToString(rnd[:]))
}

// NewToken 生成高强度 URL-Safe 无填充随机令牌（用于 Session / Access Token / WS Ticket）。
func NewToken(byteLen int) string {
	if byteLen <= 0 {
		byteLen = 32
	}
	buf := make([]byte, byteLen)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// NewTicketNo 生成可读工单号，如 WO20261216180501XXXX。
func NewTicketNo() string {
	var rnd [2]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("WO%s%04X", time.Now().Format("20060102150405"), uint16(rnd[0])<<8|uint16(rnd[1]))
}
