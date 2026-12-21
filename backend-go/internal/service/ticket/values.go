package ticket

import (
	"encoding/json"
	"fmt"
	"math"
	"net/mail"
	"regexp"
	"strings"
)

var (
	taxNoRegex  = regexp.MustCompile(`^[0-9A-Z]{15,20}$`)
	amountRegex = regexp.MustCompile(`^\d+(\.\d{1,2})?$`)

	placeholderWords = map[string]struct{}{
		"未知":        {},
		"无":         {},
		"暂无":        {},
		"不清楚":       {},
		"不知道":       {},
		"待补充":       {},
		"未提供":       {},
		"null":      {},
		"none":      {},
		"n/a":       {},
		"na":        {},
		"nil":       {},
		"undefined": {},
		"tbd":       {},
		"todo":      {},
		"-":         {},
		"--":        {},
		"/":         {},
	}

	validInvoiceFormats = map[string]struct{}{
		"PDF": {},
		"OFD": {},
		"XML": {},
	}
)

// ParsePositiveIntID 严格解析正整数工单 ID（拒绝字符串、布尔、小数、零与负数）。
func ParsePositiveIntID(val any) (int64, bool) {
	switch v := val.(type) {
	case int:
		return int64(v), v > 0
	case int32:
		return int64(v), v > 0
	case int64:
		return v, v > 0
	case json.Number:
		n, err := v.Int64()
		return n, err == nil && n > 0
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || math.Trunc(v) != v || v > float64(maxInt53) {
			return 0, false
		}
		return int64(v), true
	default:
		return 0, false
	}
}

const maxInt53 = 1<<53 - 1

func parseCanonicalAmount(val any) (string, bool) {
	if raw, ok := val.(string); ok {
		raw = strings.TrimPrefix(strings.TrimSpace(raw), "¥")
		val = json.Number(strings.TrimSpace(strings.TrimPrefix(raw, "￥")))
	}
	var amount float64
	switch v := val.(type) {
	case json.Number:
		if !amountRegex.MatchString(v.String()) {
			return "", false
		}
		var err error
		if amount, err = v.Float64(); err != nil {
			return "", false
		}
	case int:
		amount = float64(v)
	case int64:
		amount = float64(v)
	case float64:
		scaled := v * 100
		if math.IsNaN(v) || math.Abs(scaled-math.Round(scaled)) > 1e-6 {
			return "", false
		}
		amount = v
	default:
		return "", false
	}
	if amount < 0.01 || amount > 1e11 {
		return "", false
	}
	return fmt.Sprintf("%.2f", amount), true
}

func validateEmail(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 128 || strings.ContainsAny(trimmed, " \t\r\n") {
		return "", false
	}
	addr, err := mail.ParseAddress(trimmed)
	if err != nil || addr.Address != trimmed {
		return "", false
	}
	at := strings.LastIndexByte(trimmed, '@')
	if at <= 0 || at >= len(trimmed)-3 || !strings.Contains(trimmed[at+1:], ".") {
		return "", false
	}
	return strings.ToLower(trimmed), true
}

func isPlaceholder(raw string) bool {
	_, hit := placeholderWords[strings.ToLower(strings.TrimSpace(raw))]
	return hit
}

func toAnySlice(val any) ([]any, bool) {
	switch s := val.(type) {
	case []any:
		return s, true
	case []string:
		out := make([]any, len(s))
		for i, v := range s {
			out[i] = v
		}
		return out, true
	default:
		return nil, false
	}
}

func extractStringSlice(val any) []string {
	switch s := val.(type) {
	case []string:
		return append([]string(nil), s...)
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
				out = append(out, strings.TrimSpace(str))
			}
		}
		return out
	default:
		return nil
	}
}

func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, s := range list {
			if s == "" {
				continue
			}
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	return out
}

func clipRunes(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
