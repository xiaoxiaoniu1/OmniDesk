package faqengine

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	reLeadingFiller    = regexp.MustCompile(`^(你好|您好|我想问一下|想问一下|麻烦问一下|咨询一下|请问|我想问)`)
	reTrailingParticle = regexp.MustCompile(`(呢|啊|呀|吧|哦|吗)$`)
	reContextPrefix    = regexp.MustCompile(`^(那|那么|它|他|她|这个|那个|这些|那些|上述|刚才|前面|还有呢|然后呢|另外|顺便|如果不行|还是不行|没用|试了不行|第一步|第二步|第三步|上一步|下一步)`)
	reContextToken     = regexp.MustCompile(`(这个|那个|它|刚才|上面|前面|上一步|这一步|那一步|还是不行|试了没用)`)
)

// Normalize 对 FAQ 提问执行确定性文本归一化（全半角统一、大小写折叠、标点与寒暄词剥离）。
func Normalize(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	// 1. 全角 ASCII 转半角并统一转小写，同时剔除所有空白、标点与符号字符
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if r == '\u3000' {
			continue
		}
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		r = unicode.ToLower(r)
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) || isExtraPunct(r) {
			continue
		}
		b.WriteRune(r)
	}
	text := b.String()
	if text == "" {
		return ""
	}

	// 2. 去除句首寒暄填充词与句尾语气助词
	text = reLeadingFiller.ReplaceAllString(text, "")
	text = reTrailingParticle.ReplaceAllString(text, "")

	// 3. 执行确定性短语同义归一
	text = strings.ReplaceAll(text, "飞书文档", "云文档")
	text = strings.ReplaceAll(text, "打卡", "考勤")
	text = strings.ReplaceAll(text, "审批单", "审批")
	text = replaceVideoMeet(text)
	if (strings.Contains(text, "会议") || strings.Contains(text, "文档")) && strings.Contains(text, "连接") {
		text = strings.ReplaceAll(text, "连接", "链接")
	}
	return text
}

// IsContextDependent 判断当前问题是否明显依赖多轮上下文指代（命中时跳过单轮 FAQ 交给 RAG 改写）。
func IsContextDependent(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if reContextPrefix.MatchString(trimmed) {
		return true
	}
	norm := Normalize(trimmed)
	return utf8.RuneCountInString(norm) <= 14 && reContextToken.MatchString(norm)
}

// MeaningfulDetail 判断详细答案相较短答案是否有至少 20 字有效增量；无增量返回空串。
func MeaningfulDetail(shortAnswer, rawDetail string) string {
	shortTrim := strings.TrimSpace(shortAnswer)
	detail := strings.TrimSpace(rawDetail)
	if shortTrim == "" || detail == "" || detail == shortTrim {
		return ""
	}
	shortNorm := Normalize(shortTrim)
	detailNorm := Normalize(detail)
	if shortNorm == "" || detailNorm == "" || shortNorm == detailNorm {
		return ""
	}
	display := detail
	var extra int
	if strings.HasPrefix(detail, shortTrim) {
		display = strings.TrimSpace(strings.TrimPrefix(detail, shortTrim))
		extra = utf8.RuneCountInString(Normalize(display))
	} else {
		extra = utf8.RuneCountInString(detailNorm) - utf8.RuneCountInString(shortNorm)
	}
	if extra >= 20 {
		return display
	}
	return ""
}

// ManualFAQID 按产品与归一化标准问生成确定性手工 FAQ 编号（对齐 FaqIds.manual）。
func ManualFAQID(product, questionNorm string) string {
	raw := "MANUAL|" + questionNorm + "|" + product
	return "f" + SHA256Hex(raw)[:31]
}

// ImportedFAQID 按来源、源编号、产品与归一化问题生成确定性导入 FAQ 编号（对齐 FaqIds.imported）。
func ImportedFAQID(source, sourceFAQID, product, questionNorm string) string {
	stable := strings.TrimSpace(sourceFAQID)
	if stable == "" {
		stable = questionNorm
	}
	raw := source + "|" + stable + "|" + product
	return "f" + SHA256Hex(raw)[:31]
}

// VariantID 生成同义问确定性编号（对齐 FaqIds.variant）。
func VariantID(faqID, questionNorm string) string {
	return "v" + SHA256Hex(faqID+"|"+questionNorm)[:31]
}

// SHA256Hex 计算字符串的 64 位小写十六进制 SHA-256 摘要。
func SHA256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func replaceVideoMeet(text string) string {
	const target = "视频会"
	if !strings.Contains(text, target) {
		return text
	}
	var out strings.Builder
	out.Grow(len(text) + 6)
	rest := text
	for {
		idx := strings.Index(rest, target)
		if idx < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:idx])
		out.WriteString(target)
		after := rest[idx+len(target):]
		r, _ := utf8.DecodeRuneInString(after)
		if r != '议' {
			out.WriteRune('议')
		}
		rest = after
	}
	return out.String()
}

func isExtraPunct(r rune) bool {
	switch r {
	case '，', '。', '！', '？', '、', '；', '：', '“', '”', '‘', '’',
		'（', '）', '【', '】', '《', '》', '〈', '〉', '…', '—', '·', '~', '`':
		return true
	default:
		return false
	}
}
