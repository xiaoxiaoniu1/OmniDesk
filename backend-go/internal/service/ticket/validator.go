package ticket

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"
)

func validateFields(tx *gorm.DB, actor ActorContext, scene SceneCode, input map[string]any, update bool) (map[string]any, *CreateResult) {
	rules := sceneFields[scene]
	if len(rules) == 0 {
		return nil, failedCreate("UNSUPPORTED_SCENE", "", "不支持的工单场景", nil, nil)
	}
	normalized := make(map[string]any, len(rules))
	problems := make(map[string]string)
	var missing []string
	for _, rule := range rules {
		if update {
			rule.required = false
		}
		value, reason := rule.normalize(input[rule.name])
		switch {
		case reason != "":
			problems[rule.name] = reason
		case value != nil:
			normalized[rule.name] = value
		case rule.required:
			missing = append(missing, rule.name)
		}
	}
	checkAttachments(tx, actor, rules, normalized, problems)
	invalid := unknownFields(input, rules, update)
	for _, rule := range rules {
		if reason := problems[rule.name]; reason != "" {
			invalid = append(invalid, FieldError{Field: rule.name, Reason: reason})
		}
	}
	if len(missing)+len(invalid) > 0 {
		return nil, validationFailure(missing, invalid)
	}
	if update && len(normalized) == 0 {
		return nil, failedCreate("EMPTY_UPDATE", "work_order_id", "更新 Bug 工单至少需要传入一个需要补充或修改的业务字段", nil,
			[]FieldError{{Field: "work_order_id", Reason: "除 work_order_id 外未提供任何更新字段"}})
	}
	return normalized, nil
}

func unknownFields(input map[string]any, rules []fieldRule, update bool) []FieldError {
	var extras []string
	for key := range input {
		if update && key == "work_order_id" {
			continue
		}
		if !slices.ContainsFunc(rules, func(rule fieldRule) bool { return rule.name == key }) {
			extras = append(extras, key)
		}
	}
	slices.Sort(extras)
	var invalid []FieldError
	for _, key := range extras {
		invalid = append(invalid, FieldError{Field: key, Reason: "不允许传入当前场景未定义的字段"})
	}
	return invalid
}

func validationFailure(missing []string, invalid []FieldError) *CreateResult {
	if len(missing) == 0 {
		first := invalid[0]
		return failedCreate("INVALID_FIELD", first.Field, fmt.Sprintf("字段 %s 不合法：%s", first.Field, first.Reason), nil, invalid)
	}
	names := strings.Join(missing, ", ")
	if len(invalid) == 0 {
		return failedCreate("MISSING_REQUIRED_FIELD", missing[0], "缺少必填字段："+names, missing, nil)
	}
	return failedCreate("VALIDATION_FAILED", missing[0], fmt.Sprintf("缺少必填字段 [%s]，且部分字段格式不合法", names), missing, invalid)
}

// nil 且无错误表示缺省，由调用方按 required 决定是否记录到 missingFields。
func (r fieldRule) normalize(raw any) (any, string) {
	if raw == nil {
		return nil, ""
	}
	switch r.kind {
	case amountField:
		value, ok := parseCanonicalAmount(raw)
		if !ok {
			return nil, "开票金额必须为大于 0 的数字，最多保留两位小数"
		}
		return value, ""
	case listField, formatField, attachmentField:
		return r.normalizeList(raw)
	}
	text, ok := raw.(string)
	if !ok {
		return nil, "必须为字符串"
	}
	text = strings.TrimSpace(text)
	if text == "" {
		if r.required {
			return nil, ""
		}
		return nil, "传入的可选字段不能为空字符串"
	}
	if isPlaceholder(text) {
		return nil, "不能填写占位词"
	}
	if utf8.RuneCountInString(text) > r.maxRunes {
		return nil, fmt.Sprintf("长度不能超过 %d 个字符", r.maxRunes)
	}
	switch r.kind {
	case taxField:
		text = strings.ToUpper(text)
		if !taxNoRegex.MatchString(text) {
			return nil, "纳税人识别号应为 15-20 位大写字母或数字"
		}
	case emailField:
		text, ok = validateEmail(text)
		if !ok {
			return nil, "邮箱格式不正确"
		}
	}
	return text, ""
}

func (r fieldRule) normalizeList(raw any) (any, string) {
	list, ok := toAnySlice(raw)
	media := r.kind == attachmentField
	if !ok {
		if media {
			return nil, "附件字段必须为 attachment_id 字符串数组"
		}
		return nil, "必须为字符串数组"
	}
	if len(list) == 0 {
		if r.required {
			return nil, ""
		}
		if media {
			return nil, "传入的附件数组不能为空"
		}
		return nil, "传入的数组不能为空"
	}
	if len(list) < r.minItems || len(list) > r.maxItems {
		if media {
			return nil, fmt.Sprintf("附件数量不能超过 %d 个", r.maxItems)
		}
		return nil, fmt.Sprintf("元素数量必须在 %d 到 %d 之间", r.minItems, r.maxItems)
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		text, reason := r.listItem(item)
		if reason != "" {
			return nil, reason
		}
		if !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	if len(out) < r.minItems {
		return nil, fmt.Sprintf("去重后至少需要 %d 个不同元素", r.minItems)
	}
	if r.kind == formatField {
		for _, item := range out {
			if _, ok := validInvoiceFormats[item]; !ok {
				return nil, "发票格式仅支持 PDF、OFD、XML"
			}
		}
	}
	return out, ""
}

func (r fieldRule) listItem(raw any) (string, string) {
	text, ok := raw.(string)
	text = strings.TrimSpace(text)
	if r.kind == attachmentField {
		if !ok {
			return "", "attachment_id 必须为字符串"
		}
		if text == "" || isPlaceholder(text) {
			return "", "attachment_id 不能为空或占位词"
		}
		lower := strings.ToLower(text)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			return "", "禁止直接传入外部 URL，必须传会话已上传的 attachment_id"
		}
		return text, ""
	}
	if !ok {
		return "", "数组元素必须全部为字符串"
	}
	if text == "" || isPlaceholder(text) {
		return "", "数组元素不能为空或占位词"
	}
	if utf8.RuneCountInString(text) > r.maxRunes {
		return "", fmt.Sprintf("单条元素不能超过 %d 个字符", r.maxRunes)
	}
	if r.kind == formatField {
		text = strings.ToUpper(text)
	}
	return text, ""
}
