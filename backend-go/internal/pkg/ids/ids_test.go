package ids

import (
	"encoding/base64"
	"regexp"
	"strconv"
	"testing"
	"time"
)

func TestIdentifierFormats(t *testing.T) {
	before := time.Now().UnixMilli()
	id := NewID()
	if !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(id) {
		t.Fatalf("invalid id %q", id)
	}
	millis, err := strconv.ParseInt(id[:12], 16, 64)
	if err != nil || millis < before || millis > time.Now().UnixMilli() {
		t.Fatalf("invalid timestamp %d: %v", millis, err)
	}
	for size, want := range map[int]int{-1: 32, 0: 32, 1: 1, 32: 32, 64: 64} {
		token, err := base64.RawURLEncoding.DecodeString(NewToken(size))
		if err != nil || len(token) != want {
			t.Fatalf("token size %d: len=%d err=%v", size, len(token), err)
		}
	}
	if !regexp.MustCompile("^WO[0-9]{14}[0-9A-F]{4}$").MatchString(NewTicketNo()) {
		t.Fatal("invalid ticket number")
	}
}
