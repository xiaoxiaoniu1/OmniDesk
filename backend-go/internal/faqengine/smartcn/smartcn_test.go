package smartcn

import (
	"slices"
	"testing"
)

func TestHHMMChineseAndEnglishSegmentation(t *testing.T) {
	got := Tokens("如何申请开具增值税专用发票？")
	for _, mustContain := range []string{"如何", "申请", "开具", "增值税", "专用", "发票"} {
		if !slices.Contains(got, mustContain) {
			t.Fatalf("expected SmartCN tokens %v to contain %q", got, mustContain)
		}
	}
	// 验证不会产生固定二元 Bigram 切分的跨词伪词噪音
	for _, noise := range []string{"何申", "请开", "具增", "票抬"} {
		if slices.Contains(got, noise) {
			t.Fatalf("unexpected cross-word bigram noise %q in SmartCN tokens %v", noise, got)
		}
	}

	mixed := Tokens("重置Admin管理员Applications密码123")
	if !slices.Contains(mixed, "admin") || !slices.Contains(mixed, "applic") || !slices.Contains(mixed, "123") {
		t.Fatalf("expected english lowercasing + Porter stemming + digit extraction, got %v", mixed)
	}
}
