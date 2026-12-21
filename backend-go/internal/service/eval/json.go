package eval

import (
	"encoding/json"
	"strings"

	aiv1 "github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen/ai/v1"
)

func parseContextSnippets(rawJSON string, fallbackSources []*aiv1.SourceCitation) []ContextSnippet {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed != "" && trimmed != "[]" {
		var rawItems []map[string]any
		if err := json.Unmarshal([]byte(trimmed), &rawItems); err == nil && len(rawItems) > 0 {
			out := make([]ContextSnippet, 0, len(rawItems))
			for _, m := range rawItems {
				docID := firstString(m, "docId", "doc_id")
				product := firstString(m, "product")
				title := firstString(m, "title")
				sourceURL := firstString(m, "sourceUrl", "source_url", "url")
				text := firstString(m, "text", "snippet", "content")
				score := firstFloat(m, "score")
				out = append(out, ContextSnippet{
					DocID:     docID,
					Product:   product,
					Title:     title,
					SourceURL: sourceURL,
					Text:      text,
					Score:     score,
				})
			}
			return out
		}
	}
	if len(fallbackSources) > 0 {
		out := make([]ContextSnippet, 0, len(fallbackSources))
		for _, src := range fallbackSources {
			out = append(out, ContextSnippet{
				DocID:     src.GetDocId(),
				Product:   src.GetProduct(),
				Title:     src.GetTitle(),
				SourceURL: src.GetUrl(),
				Text:      src.GetSnippet(),
				Score:     src.GetScore(),
			})
		}
		return out
	}
	return []ContextSnippet{}
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s, isStr := v.(string); isStr && s != "" {
				return s
			}
		}
	}
	return ""
}

func firstFloat(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch n := v.(type) {
			case float64:
				return n
			case int:
				return float64(n)
			}
		}
	}
	return 0
}

func parseJSONObject(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func parseJSONObjectList(raw string) []map[string]any {
	if strings.TrimSpace(raw) == "" {
		return []map[string]any{}
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(raw), &list); err != nil || list == nil {
		return []map[string]any{}
	}
	return list
}

func parseStringSlice(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil || list == nil {
		return []string{}
	}
	return list
}

func optionalStringPtr(raw string, maxRunes int) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	clipped := clipEvalStr(trimmed, maxRunes)
	return &clipped
}

func clipEvalStr(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

func nonEmptyStr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
