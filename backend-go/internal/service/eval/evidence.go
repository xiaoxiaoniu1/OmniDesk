package eval

import (
	"strings"
	"unicode"
)

// MatchesExpectedChannel 判断实际通道是否命中预期通道；ANY 返回 nil。
func MatchesExpectedChannel(expected, actual string) *bool {
	exp := strings.ToUpper(strings.TrimSpace(expected))
	if exp == "" || exp == "ANY" {
		return nil
	}
	var matched bool
	switch exp {
	case "FAQ":
		matched = actual == ChannelFAQDirect
	case "RAG":
		matched = actual == ChannelRAGDoc || actual == ChannelRAGFAQBridge
	case "REJECT":
		matched = actual == ChannelNoEvidence
	default:
		matched = false
	}
	return &matched
}

// CheckMissingEvidence 校验黄金文档与关键证据短语是否出现在召回上下文片段中。
func CheckMissingEvidence(goldenDocID string, evidenceList []string, contexts []ContextSnippet) []string {
	if len(evidenceList) == 0 {
		return []string{}
	}
	expectedPrefix := ""
	if trimmed := strings.TrimSpace(goldenDocID); trimmed != "" {
		expectedPrefix = "doc:" + trimmed + "#"
	}

	var corpus strings.Builder
	for _, snippet := range contexts {
		docID := strings.TrimSpace(snippet.DocID)
		if expectedPrefix == "" || strings.HasPrefix(docID, expectedPrefix) || docID == strings.TrimSpace(goldenDocID) {
			corpus.WriteString(snippet.Text)
		}
	}
	normalizedCorpus := stripAllWhitespace(corpus.String())
	missing := make([]string, 0)
	for _, fact := range evidenceList {
		trimmed := strings.TrimSpace(fact)
		if trimmed == "" {
			continue
		}
		if !strings.Contains(normalizedCorpus, stripAllWhitespace(trimmed)) {
			missing = append(missing, fact)
		}
	}
	return missing
}

func stripAllWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
