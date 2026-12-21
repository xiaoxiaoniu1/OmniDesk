package logger

import (
	"sync"
	"testing"
)

func TestMaskIdentity(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", "***"}, {"ab", "a***"}, {"abc", "ab***"}, {"  李小明 ", "李小***"},
	} {
		if got := MaskUsername(tc.raw); got != tc.want {
			t.Errorf("MaskUsername = %q, want %q", got, tc.want)
		}
	}
	for _, tc := range []struct{ raw, want string }{
		{"invalid", "***"}, {"a@", "***"}, {"a@b@c", "***"}, {"ab@example.org", "a***@example.org"}, {"张晓明@example.org", "张晓***@example.org"},
	} {
		if got := MaskEmail(tc.raw); got != tc.want {
			t.Errorf("MaskEmail = %q, want %q", got, tc.want)
		}
	}
}

func TestConcurrentLogger(t *testing.T) {
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l := L(); l == nil || l != L() {
				t.Error("unstable logger")
			}
		}()
	}
	wg.Wait()
}
