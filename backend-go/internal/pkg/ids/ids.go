package ids

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"time"
)

// NewID 按大端序写入 48 位毫秒时间戳，后接 80 位随机数。
func NewID() string {
	var id [16]byte
	binary.BigEndian.PutUint64(id[:8], uint64(time.Now().UnixMilli())<<16)
	rand.Read(id[6:])
	return hex.EncodeToString(id[:])
}

// NewToken 生成无填充的 URL 安全令牌，默认使用 32 字节随机数。
func NewToken(byteLen int) string {
	if byteLen <= 0 {
		byteLen = 32
	}
	buf := make([]byte, byteLen)
	rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// NewTicketNo 返回带本地时间和四位大写十六进制后缀的工单号。
func NewTicketNo() string {
	var suffix [2]byte
	rand.Read(suffix[:])
	return fmt.Sprintf("WO%s%X", time.Now().Format("20060102150405"), suffix)
}
