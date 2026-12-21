package ticket

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type orderPayload struct {
	title, module                         string
	payloadJSON, attachmentJSON, diffJSON string
	dedupHash                             string
}

// 创建和增量修改共用落库格式，审计只记录本次提交的脱敏字段。
func encodePayload(scene SceneMeta, fields, changes map[string]any) (orderPayload, error) {
	ids := attachmentIDs(sceneFields[scene.Code], fields)
	payload, err := json.Marshal(fields)
	if err != nil {
		return orderPayload{}, err
	}
	attachments, err := json.Marshal(ids)
	if err != nil {
		return orderPayload{}, err
	}
	diff, err := json.Marshal(sanitizeDiffPayload(changes))
	if err != nil {
		return orderPayload{}, err
	}
	title, module, hash := describeOrder(scene, fields, ids)
	return orderPayload{
		title:          clipRunes(title, 200),
		module:         clipRunes(module, 64),
		dedupHash:      hash,
		payloadJSON:    string(payload),
		attachmentJSON: string(attachments),
		diffJSON:       string(diff),
	}, nil
}

// 去重键各分量的顺序与历史工单保持一致。
func describeOrder(scene SceneMeta, fields map[string]any, ids []string) (title, module, hash string) {
	text := func(key string) string {
		v, _ := fields[key].(string)
		return v
	}
	digest := func(parts ...string) string {
		sum := sha256.Sum256([]byte(string(scene.Code) + "|" + strings.Join(parts, "|")))
		return hex.EncodeToString(sum[:])
	}
	if scene.Code == SceneBugGeneral {
		title, module = text("ticket_title"), text("module_name")
		hash = digest(strings.ToLower(title), strings.ToLower(text("problem_description")))
		if module != "" {
			title = fmt.Sprintf("[%s] %s", module, title)
		}
		return title, module, hash
	}

	company, tax := text("company_name"), text("tax_no")
	amount, email := text("invoice_amount"), text("email")
	switch scene.Code {
	case SceneInvoiceResend:
		title = scene.DisplayName
		if company != "" {
			title += " - " + maskCompany(company)
		} else if amount != "" {
			title += fmt.Sprintf("（金额 ¥%s）", amount)
		}
		return title, "", digest(text("invoice_no"), email, text("resend_reason"))
	case SceneInvoiceReissue:
		company = text("target_company_name")
		hash = digest(text("original_invoice_no"), text("target_tax_no"), amount, email)
	case SceneInvoiceHarmony:
		hash = digest(text("order_no"), tax, amount, email)
	case SceneInvoiceMerge:
		numbers := extractStringSlice(fields["transaction_nos"])
		slices.Sort(numbers)
		title = fmt.Sprintf("%s - %s（%d 笔合并，金额 ¥%s）", scene.DisplayName, maskCompany(company), len(numbers), amount)
		return title, "", digest(tax, strings.Join(numbers, ","), amount, email)
	default:
		sorted := slices.Clone(ids)
		slices.Sort(sorted)
		hash = digest(tax, amount, email, strings.Join(sorted, ","))
	}
	return fmt.Sprintf("%s - %s（金额 ¥%s）", scene.DisplayName, maskCompany(company), amount), "", hash
}

// 普通字段覆盖，媒体列表按原有顺序追加去重。更新不改变建单时的去重摘要。
func mergeBugFields(existing, changes map[string]any) (map[string]any, *CreateResult) {
	merged := maps.Clone(existing)
	delete(merged, "work_order_id")
	maps.Copy(merged, changes)
	for _, r := range sceneFields[SceneBugGeneral] {
		if r.kind != attachmentField || changes[r.name] == nil {
			continue
		}
		combined := mergeUniqueStrings(extractStringSlice(existing[r.name]), extractStringSlice(changes[r.name]))
		if len(combined) > r.maxItems {
			message := fmt.Sprintf("字段 %s 合并后附件总数不能超过 %d 个", r.name, r.maxItems)
			return nil, failedCreate("ATTACHMENT_LIMIT_EXCEEDED", r.name, message, nil,
				[]FieldError{{Field: r.name, Reason: fmt.Sprintf("合并后附件数量超过上限 %d", r.maxItems)}})
		}
		merged[r.name] = combined
	}
	return merged, nil
}

func sanitizeDiffPayload(normalized map[string]any) map[string]any {
	out := make(map[string]any, len(normalized))
	for k, v := range normalized {
		switch k {
		case "email", "contact":
			out[k] = "[masked]"
		case "tax_no", "target_tax_no", "original_tax_no":
			if s, ok := v.(string); ok && len(s) > 6 {
				out[k] = s[:4] + "****" + s[len(s)-2:]
			} else {
				out[k] = "[masked]"
			}
		default:
			out[k] = v
		}
	}
	return out
}

func maskCompany(name string) string {
	runes := []rune(strings.TrimSpace(name))
	if len(runes) <= 6 {
		return string(runes)
	}
	return string(runes[:6]) + "..."
}

func parseJSONMap(raw string) map[string]any {
	out := make(map[string]any)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil || out == nil {
		return make(map[string]any)
	}
	return out
}

func parseJSONStringList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return []string{}
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}
