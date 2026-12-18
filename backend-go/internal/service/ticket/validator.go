package ticket

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/mail"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/xiaoxiaoniu1/OmniDesk/backend-go/internal/model"
	"gorm.io/gorm"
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

type validationOutcome struct {
	valid             bool
	errorCode         string
	message           string
	missingFields     []string
	invalidFields     []FieldError
	normalizedPayload map[string]any
	diffPayload       map[string]any
	attachmentIDs     []string
	titleSummary      string
	moduleName        string
	bizDedupHash      string
}

type fieldChecker struct {
	ctx        context.Context
	db         *gorm.DB
	actor      ActorContext
	payload    map[string]any
	missing    []string
	invalid    []FieldError
	normalized map[string]any
	attIDs     []string
	attSeen    map[string]struct{}
}

func newFieldChecker(ctx context.Context, db *gorm.DB, actor ActorContext, payload map[string]any) *fieldChecker {
	return &fieldChecker{
		ctx:        ctx,
		db:         db,
		actor:      actor,
		payload:    payload,
		normalized: make(map[string]any),
		attSeen:    make(map[string]struct{}),
	}
}

func (c *fieldChecker) rejectUnknownFields(allowed map[string]struct{}) {
	var extras []string
	for k := range c.payload {
		if _, ok := allowed[k]; !ok {
			extras = append(extras, k)
		}
	}
	sort.Strings(extras)
	for _, k := range extras {
		c.invalid = append(c.invalid, FieldError{
			Field:  k,
			Reason: "不允许传入当前场景未定义的字段",
		})
	}
}

func (c *fieldChecker) requireString(field string, maxRunes int) string {
	val, exists := c.payload[field]
	if !exists || val == nil {
		c.missing = append(c.missing, field)
		return ""
	}
	str, ok := val.(string)
	if !ok {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "必须为字符串"})
		return ""
	}
	trimmed := strings.TrimSpace(str)
	if trimmed == "" {
		c.missing = append(c.missing, field)
		return ""
	}
	if isPlaceholder(trimmed) {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "不能填写占位词"})
		return ""
	}
	if maxRunes > 0 && utf8.RuneCountInString(trimmed) > maxRunes {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: fmt.Sprintf("长度不能超过 %d 个字符", maxRunes)})
		return ""
	}
	c.normalized[field] = trimmed
	return trimmed
}

func (c *fieldChecker) optionalString(field string, maxRunes int) (string, bool) {
	val, exists := c.payload[field]
	if !exists || val == nil {
		return "", false
	}
	str, ok := val.(string)
	if !ok {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "必须为字符串"})
		return "", false
	}
	trimmed := strings.TrimSpace(str)
	if trimmed == "" {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "传入的可选字段不能为空字符串"})
		return "", false
	}
	if isPlaceholder(trimmed) {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "不能填写占位词"})
		return "", false
	}
	if maxRunes > 0 && utf8.RuneCountInString(trimmed) > maxRunes {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: fmt.Sprintf("长度不能超过 %d 个字符", maxRunes)})
		return "", false
	}
	c.normalized[field] = trimmed
	return trimmed, true
}

func (c *fieldChecker) requireTaxNo(field string) string {
	raw := c.requireString(field, 20)
	if raw == "" {
		return ""
	}
	upper := strings.ToUpper(raw)
	if !taxNoRegex.MatchString(upper) {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "纳税人识别号应为 15-20 位大写字母或数字"})
		delete(c.normalized, field)
		return ""
	}
	c.normalized[field] = upper
	return upper
}

func (c *fieldChecker) optionalTaxNo(field string) string {
	raw, ok := c.optionalString(field, 20)
	if !ok {
		return ""
	}
	upper := strings.ToUpper(raw)
	if !taxNoRegex.MatchString(upper) {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "纳税人识别号应为 15-20 位大写字母或数字"})
		delete(c.normalized, field)
		return ""
	}
	c.normalized[field] = upper
	return upper
}

func (c *fieldChecker) requireAmount(field string) string {
	val, exists := c.payload[field]
	if !exists || val == nil {
		c.missing = append(c.missing, field)
		return ""
	}
	norm, ok := parseCanonicalAmount(val)
	if !ok {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "开票金额必须为大于 0 的数字，最多保留两位小数"})
		return ""
	}
	c.normalized[field] = norm
	return norm
}

func (c *fieldChecker) optionalAmount(field string) string {
	val, exists := c.payload[field]
	if !exists || val == nil {
		return ""
	}
	norm, ok := parseCanonicalAmount(val)
	if !ok {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "开票金额必须为大于 0 的数字，最多保留两位小数"})
		return ""
	}
	c.normalized[field] = norm
	return norm
}

func (c *fieldChecker) requireEmail(field string) string {
	raw := c.requireString(field, 128)
	if raw == "" {
		return ""
	}
	norm, ok := validateEmail(raw)
	if !ok {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "邮箱格式不正确"})
		delete(c.normalized, field)
		return ""
	}
	c.normalized[field] = norm
	return norm
}

func (c *fieldChecker) stringList(field string, required bool, minItems, maxItems, maxItemRunes int, requireDistinctMin bool) ([]string, bool) {
	val, exists := c.payload[field]
	if !exists || val == nil {
		if required {
			c.missing = append(c.missing, field)
		}
		return nil, false
	}
	rawList, ok := toAnySlice(val)
	if !ok {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "必须为字符串数组"})
		return nil, false
	}
	if len(rawList) == 0 {
		if required {
			c.missing = append(c.missing, field)
		} else {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "传入的数组不能为空"})
		}
		return nil, false
	}
	if len(rawList) < minItems || len(rawList) > maxItems {
		c.invalid = append(c.invalid, FieldError{
			Field:  field,
			Reason: fmt.Sprintf("元素数量必须在 %d 到 %d 之间", minItems, maxItems),
		})
		return nil, false
	}
	out := make([]string, 0, len(rawList))
	seen := make(map[string]struct{}, len(rawList))
	for _, item := range rawList {
		s, isStr := item.(string)
		if !isStr {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "数组元素必须全部为字符串"})
			return nil, false
		}
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || isPlaceholder(trimmed) {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "数组元素不能为空或占位词"})
			return nil, false
		}
		if maxItemRunes > 0 && utf8.RuneCountInString(trimmed) > maxItemRunes {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: fmt.Sprintf("单条元素不能超过 %d 个字符", maxItemRunes)})
			return nil, false
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	if requireDistinctMin && len(out) < minItems {
		c.invalid = append(c.invalid, FieldError{
			Field:  field,
			Reason: fmt.Sprintf("去重后至少需要 %d 个不同元素", minItems),
		})
		return nil, false
	}
	c.normalized[field] = out
	return out, true
}

func (c *fieldChecker) invoiceFormats(field string, required bool) []string {
	list, ok := c.stringList(field, required, 1, 3, 16, false)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, item := range list {
		up := strings.ToUpper(item)
		if _, allowed := validInvoiceFormats[up]; !allowed {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "发票格式仅支持 PDF、OFD、XML"})
			delete(c.normalized, field)
			return nil
		}
		if _, dup := seen[up]; !dup {
			seen[up] = struct{}{}
			out = append(out, up)
		}
	}
	c.normalized[field] = out
	return out
}

func (c *fieldChecker) attachmentList(field string, required bool, mediaPrefix string, maxItems int) ([]string, bool) {
	val, exists := c.payload[field]
	if !exists || val == nil {
		if required {
			c.missing = append(c.missing, field)
		}
		return nil, false
	}
	rawList, ok := toAnySlice(val)
	if !ok {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "附件字段必须为 attachment_id 字符串数组"})
		return nil, false
	}
	if len(rawList) == 0 {
		if required {
			c.missing = append(c.missing, field)
		} else {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "传入的附件数组不能为空"})
		}
		return nil, false
	}
	if len(rawList) > maxItems {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: fmt.Sprintf("附件数量不能超过 %d 个", maxItems)})
		return nil, false
	}

	ids := make([]string, 0, len(rawList))
	seenLocal := make(map[string]struct{}, len(rawList))
	for _, item := range rawList {
		s, isStr := item.(string)
		if !isStr {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "attachment_id 必须为字符串"})
			return nil, false
		}
		id := strings.TrimSpace(s)
		if id == "" || isPlaceholder(id) {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "attachment_id 不能为空或占位词"})
			return nil, false
		}
		lowerID := strings.ToLower(id)
		if strings.HasPrefix(lowerID, "http://") || strings.HasPrefix(lowerID, "https://") {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "禁止直接传入外部 URL，必须传会话已上传的 attachment_id"})
			return nil, false
		}
		if _, dup := seenLocal[id]; !dup {
			seenLocal[id] = struct{}{}
			ids = append(ids, id)
		}
	}

	// 向数据库复核附件归属、READY 状态、已关联消息及媒体类型前缀。
	var rows []model.IMAttachment
	if err := c.db.WithContext(c.ctx).Where("attachment_id IN ?", ids).Find(&rows).Error; err != nil {
		c.invalid = append(c.invalid, FieldError{Field: field, Reason: "附件校验失败"})
		return nil, false
	}
	byID := make(map[string]model.IMAttachment, len(rows))
	for _, row := range rows {
		byID[row.AttachmentID] = row
	}
	for _, id := range ids {
		row, found := byID[id]
		if !found {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "附件不存在：" + id})
			return nil, false
		}
		if row.CustomerID != c.actor.CustomerID {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "无权引用非本人上传的附件：" + id})
			return nil, false
		}
		if c.actor.ConversationID != "" && row.ConversationID != "" && row.ConversationID != c.actor.ConversationID {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "附件不属于当前会话：" + id})
			return nil, false
		}
		if row.State != "READY" {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "附件尚未完成上传确认：" + id})
			return nil, false
		}
		if row.MessageID == nil || strings.TrimSpace(*row.MessageID) == "" {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "附件尚未在会话消息中发送确认：" + id})
			return nil, false
		}
		if mediaPrefix != "" && !strings.HasPrefix(strings.ToLower(row.Mime), mediaPrefix) {
			c.invalid = append(c.invalid, FieldError{Field: field, Reason: "附件媒体类型不匹配，要求 " + mediaPrefix + "*"})
			return nil, false
		}
	}

	c.normalized[field] = ids
	for _, id := range ids {
		if _, ok := c.attSeen[id]; !ok {
			c.attSeen[id] = struct{}{}
			c.attIDs = append(c.attIDs, id)
		}
	}
	return ids, true
}

func (c *fieldChecker) failOutcome() validationOutcome {
	code := "INVALID_FIELD"
	msg := "工单参数校验未通过"
	if len(c.missing) > 0 && len(c.invalid) == 0 {
		code = "MISSING_REQUIRED_FIELD"
		msg = "缺少必填字段：" + strings.Join(c.missing, ", ")
	} else if len(c.missing) > 0 && len(c.invalid) > 0 {
		code = "VALIDATION_FAILED"
		msg = fmt.Sprintf("缺少必填字段 [%s]，且部分字段格式不合法", strings.Join(c.missing, ", "))
	} else if len(c.invalid) > 0 {
		msg = fmt.Sprintf("字段 %s 不合法：%s", c.invalid[0].Field, c.invalid[0].Reason)
	}
	return validationOutcome{
		valid:         false,
		errorCode:     code,
		message:       msg,
		missingFields: c.missing,
		invalidFields: c.invalid,
	}
}

func (c *fieldChecker) ok() bool {
	return len(c.missing) == 0 && len(c.invalid) == 0
}

// validateSceneCreate 按 8 个场景规则执行创建期强校验。
func validateSceneCreate(ctx context.Context, db *gorm.DB, scene SceneMeta, actor ActorContext, payload map[string]any) validationOutcome {
	switch scene.Code {
	case SceneBugGeneral:
		return validateBugCreate(ctx, db, actor, payload)
	case SceneInvoiceReissue:
		return validateInvoiceReissue(ctx, db, scene, actor, payload)
	case SceneInvoiceResend:
		return validateInvoiceResend(ctx, db, scene, actor, payload)
	case SceneInvoiceVatSpecial:
		return validateStandardAttachmentInvoice(ctx, db, scene, actor, payload, "order_receipt_image_list")
	case SceneInvoicePublicTransfer:
		return validateStandardAttachmentInvoice(ctx, db, scene, actor, payload, "transfer_image_list")
	case SceneInvoiceHarmony:
		return validateInvoiceHarmony(ctx, db, scene, actor, payload)
	case SceneInvoiceMerge:
		return validateInvoiceMerge(ctx, db, scene, actor, payload)
	case SceneInvoiceStuck:
		return validateStandardAttachmentInvoice(ctx, db, scene, actor, payload, "progress_image_list")
	default:
		return validationOutcome{
			valid:     false,
			errorCode: "UNSUPPORTED_SCENE",
			message:   "不支持的工单场景",
		}
	}
}

var bugCreateAllowed = stringSet(
	"ticket_title",
	"problem_description",
	"module_name",
	"reproduction_steps",
	"expected_result",
	"occurrence_time",
	"occurrence_frequency",
	"attempted_solutions",
	"original_image_list",
	"original_video_list",
	"effect_image_list",
	"effect_video_list",
	"contact",
	"additional_information",
	"keywords",
)

var bugUpdateAllowed = stringSet(
	"work_order_id",
	"ticket_title",
	"problem_description",
	"module_name",
	"reproduction_steps",
	"expected_result",
	"occurrence_time",
	"occurrence_frequency",
	"attempted_solutions",
	"original_image_list",
	"original_video_list",
	"effect_image_list",
	"effect_video_list",
	"contact",
	"additional_information",
	"keywords",
)

var bugMediaFields = []struct {
	field  string
	prefix string
}{
	{"original_image_list", "image/"},
	{"original_video_list", "video/"},
	{"effect_image_list", "image/"},
	{"effect_video_list", "video/"},
}

func validateBugCreate(ctx context.Context, db *gorm.DB, actor ActorContext, payload map[string]any) validationOutcome {
	c := newFieldChecker(ctx, db, actor, payload)
	c.rejectUnknownFields(bugCreateAllowed)

	title := c.requireString("ticket_title", 150)
	desc := c.requireString("problem_description", 1000)
	module, _ := c.optionalString("module_name", 50)
	c.optionalString("reproduction_steps", 1000)
	c.optionalString("expected_result", 500)
	c.optionalString("occurrence_time", 100)
	c.optionalString("occurrence_frequency", 100)
	c.stringList("attempted_solutions", false, 1, 10, 300, false)
	for _, mf := range bugMediaFields {
		c.attachmentList(mf.field, false, mf.prefix, 10)
	}
	c.optionalString("contact", 200)
	c.optionalString("additional_information", 1000)
	c.stringList("keywords", false, 1, 20, 50, false)

	if !c.ok() {
		return c.failOutcome()
	}
	summary := title
	if module != "" {
		summary = fmt.Sprintf("[%s] %s", module, title)
	}
	return validationOutcome{
		valid:             true,
		normalizedPayload: c.normalized,
		diffPayload:       sanitizeDiffPayload(c.normalized),
		attachmentIDs:     c.attIDs,
		titleSummary:      clipRunes(summary, 200),
		moduleName:        clipRunes(module, 64),
		bizDedupHash:      sha256Hex(string(SceneBugGeneral) + "|" + strings.ToLower(title) + "|" + strings.ToLower(desc)),
	}
}

// validateAndMergeBugUpdate 校验增量更新字段并与存量 Payload 合并（标量/普通列表覆盖，四类媒体列表追加去重）。
func validateAndMergeBugUpdate(ctx context.Context, db *gorm.DB, actor ActorContext, incoming, existing map[string]any) validationOutcome {
	c := newFieldChecker(ctx, db, actor, incoming)
	c.rejectUnknownFields(bugUpdateAllowed)

	c.optionalString("ticket_title", 150)
	c.optionalString("problem_description", 1000)
	c.optionalString("module_name", 50)
	c.optionalString("reproduction_steps", 1000)
	c.optionalString("expected_result", 500)
	c.optionalString("occurrence_time", 100)
	c.optionalString("occurrence_frequency", 100)
	c.stringList("attempted_solutions", false, 1, 10, 300, false)
	for _, mf := range bugMediaFields {
		c.attachmentList(mf.field, false, mf.prefix, 10)
	}
	c.optionalString("contact", 200)
	c.optionalString("additional_information", 1000)
	c.stringList("keywords", false, 1, 20, 50, false)

	if !c.ok() {
		return c.failOutcome()
	}
	if len(c.normalized) == 0 {
		return validationOutcome{
			valid:     false,
			errorCode: "EMPTY_UPDATE",
			message:   "更新 Bug 工单至少需要传入一个需要补充或修改的业务字段",
			invalidFields: []FieldError{{
				Field:  "work_order_id",
				Reason: "除 work_order_id 外未提供任何更新字段",
			}},
		}
	}

	merged := make(map[string]any, len(existing)+len(c.normalized))
	for k, v := range existing {
		if k != "work_order_id" {
			merged[k] = v
		}
	}
	mediaSet := make(map[string]struct{}, len(bugMediaFields))
	for _, mf := range bugMediaFields {
		mediaSet[mf.field] = struct{}{}
	}
	for k, v := range c.normalized {
		if _, isMedia := mediaSet[k]; isMedia {
			oldIDs := extractStringSlice(existing[k])
			newIDs := extractStringSlice(v)
			combined := mergeUniqueStrings(oldIDs, newIDs)
			if len(combined) > 10 {
				return validationOutcome{
					valid:     false,
					errorCode: "ATTACHMENT_LIMIT_EXCEEDED",
					message:   fmt.Sprintf("字段 %s 合并后附件总数不能超过 10 个", k),
					invalidFields: []FieldError{{
						Field:  k,
						Reason: "合并后附件数量超过上限 10",
					}},
				}
			}
			merged[k] = combined
		} else {
			merged[k] = v
		}
	}

	var allAttachments []string
	attSeen := make(map[string]struct{})
	for _, mf := range bugMediaFields {
		for _, id := range extractStringSlice(merged[mf.field]) {
			if _, ok := attSeen[id]; !ok {
				attSeen[id] = struct{}{}
				allAttachments = append(allAttachments, id)
			}
		}
	}

	title, _ := merged["ticket_title"].(string)
	module, _ := merged["module_name"].(string)
	summary := title
	if module != "" {
		summary = fmt.Sprintf("[%s] %s", module, title)
	}
	return validationOutcome{
		valid:             true,
		normalizedPayload: merged,
		diffPayload:       sanitizeDiffPayload(c.normalized),
		attachmentIDs:     allAttachments,
		titleSummary:      clipRunes(summary, 200),
		moduleName:        clipRunes(module, 64),
	}
}

func validateInvoiceReissue(ctx context.Context, db *gorm.DB, scene SceneMeta, actor ActorContext, payload map[string]any) validationOutcome {
	c := newFieldChecker(ctx, db, actor, payload)
	c.rejectUnknownFields(stringSet(
		"original_invoice_no",
		"original_company_name",
		"original_tax_no",
		"original_invoice_image_list",
		"target_company_name",
		"target_tax_no",
		"invoice_amount",
		"reissue_reason",
		"email",
		"special_notes",
	))
	origNo := c.requireString("original_invoice_no", 64)
	c.requireString("original_company_name", 128)
	c.optionalTaxNo("original_tax_no")
	c.attachmentList("original_invoice_image_list", true, "image/", 10)
	targetCompany := c.requireString("target_company_name", 128)
	targetTax := c.requireTaxNo("target_tax_no")
	amt := c.requireAmount("invoice_amount")
	c.requireString("reissue_reason", 500)
	email := c.requireEmail("email")
	c.optionalString("special_notes", 500)

	if !c.ok() {
		return c.failOutcome()
	}
	summary := fmt.Sprintf("%s - %s（金额 ¥%s）", scene.DisplayName, maskCompany(targetCompany), amt)
	dedup := sha256Hex(strings.Join([]string{string(scene.Code), origNo, targetTax, amt, email}, "|"))
	return validationOutcome{
		valid:             true,
		normalizedPayload: c.normalized,
		diffPayload:       sanitizeDiffPayload(c.normalized),
		attachmentIDs:     c.attIDs,
		titleSummary:      clipRunes(summary, 200),
		bizDedupHash:      dedup,
	}
}

func validateInvoiceResend(ctx context.Context, db *gorm.DB, scene SceneMeta, actor ActorContext, payload map[string]any) validationOutcome {
	c := newFieldChecker(ctx, db, actor, payload)
	c.rejectUnknownFields(stringSet(
		"invoice_no",
		"company_name",
		"invoice_amount",
		"email",
		"resend_reason",
		"invoice_formats",
		"invoice_image_list",
	))
	invNo, _ := c.optionalString("invoice_no", 64)
	company, _ := c.optionalString("company_name", 128)
	amt := c.optionalAmount("invoice_amount")
	email := c.requireEmail("email")
	reason := c.requireString("resend_reason", 500)
	c.invoiceFormats("invoice_formats", false)
	c.attachmentList("invoice_image_list", false, "image/", 10)

	if !c.ok() {
		return c.failOutcome()
	}
	summary := scene.DisplayName
	if company != "" {
		summary = fmt.Sprintf("%s - %s", scene.DisplayName, maskCompany(company))
	} else if amt != "" {
		summary = fmt.Sprintf("%s（金额 ¥%s）", scene.DisplayName, amt)
	}
	dedup := sha256Hex(strings.Join([]string{string(scene.Code), invNo, email, reason}, "|"))
	return validationOutcome{
		valid:             true,
		normalizedPayload: c.normalized,
		diffPayload:       sanitizeDiffPayload(c.normalized),
		attachmentIDs:     c.attIDs,
		titleSummary:      clipRunes(summary, 200),
		bizDedupHash:      dedup,
	}
}

func validateStandardAttachmentInvoice(ctx context.Context, db *gorm.DB, scene SceneMeta, actor ActorContext, payload map[string]any, requiredAttField string) validationOutcome {
	c := newFieldChecker(ctx, db, actor, payload)
	c.rejectUnknownFields(stringSet(
		"company_name",
		"tax_no",
		"invoice_amount",
		"email",
		"invoice_formats",
		"special_notes",
		requiredAttField,
	))
	company := c.requireString("company_name", 128)
	taxNo := c.requireTaxNo("tax_no")
	amt := c.requireAmount("invoice_amount")
	email := c.requireEmail("email")
	c.invoiceFormats("invoice_formats", true)
	c.optionalString("special_notes", 500)
	attIDs, _ := c.attachmentList(requiredAttField, true, "image/", 10)

	if !c.ok() {
		return c.failOutcome()
	}
	sortedAtts := append([]string(nil), attIDs...)
	sort.Strings(sortedAtts)
	summary := fmt.Sprintf("%s - %s（金额 ¥%s）", scene.DisplayName, maskCompany(company), amt)
	dedup := sha256Hex(strings.Join([]string{string(scene.Code), taxNo, amt, email, strings.Join(sortedAtts, ",")}, "|"))
	return validationOutcome{
		valid:             true,
		normalizedPayload: c.normalized,
		diffPayload:       sanitizeDiffPayload(c.normalized),
		attachmentIDs:     c.attIDs,
		titleSummary:      clipRunes(summary, 200),
		bizDedupHash:      dedup,
	}
}

func validateInvoiceHarmony(ctx context.Context, db *gorm.DB, scene SceneMeta, actor ActorContext, payload map[string]any) validationOutcome {
	c := newFieldChecker(ctx, db, actor, payload)
	c.rejectUnknownFields(stringSet(
		"company_name",
		"tax_no",
		"invoice_amount",
		"email",
		"invoice_formats",
		"special_notes",
		"order_no",
		"order_image_list",
	))
	company := c.requireString("company_name", 128)
	taxNo := c.requireTaxNo("tax_no")
	amt := c.requireAmount("invoice_amount")
	email := c.requireEmail("email")
	c.invoiceFormats("invoice_formats", true)
	c.optionalString("special_notes", 500)
	orderNo := c.requireString("order_no", 128)
	c.attachmentList("order_image_list", false, "image/", 10)

	if !c.ok() {
		return c.failOutcome()
	}
	summary := fmt.Sprintf("%s - %s（金额 ¥%s）", scene.DisplayName, maskCompany(company), amt)
	dedup := sha256Hex(strings.Join([]string{string(scene.Code), orderNo, taxNo, amt, email}, "|"))
	return validationOutcome{
		valid:             true,
		normalizedPayload: c.normalized,
		diffPayload:       sanitizeDiffPayload(c.normalized),
		attachmentIDs:     c.attIDs,
		titleSummary:      clipRunes(summary, 200),
		bizDedupHash:      dedup,
	}
}

func validateInvoiceMerge(ctx context.Context, db *gorm.DB, scene SceneMeta, actor ActorContext, payload map[string]any) validationOutcome {
	c := newFieldChecker(ctx, db, actor, payload)
	c.rejectUnknownFields(stringSet(
		"company_name",
		"tax_no",
		"invoice_amount",
		"email",
		"invoice_formats",
		"special_notes",
		"transaction_nos",
		"order_image_list",
	))
	company := c.requireString("company_name", 128)
	taxNo := c.requireTaxNo("tax_no")
	amt := c.requireAmount("invoice_amount")
	email := c.requireEmail("email")
	c.invoiceFormats("invoice_formats", true)
	c.optionalString("special_notes", 500)
	txNos, _ := c.stringList("transaction_nos", true, 2, 50, 128, true)
	c.attachmentList("order_image_list", false, "image/", 10)

	if !c.ok() {
		return c.failOutcome()
	}
	sortedTx := append([]string(nil), txNos...)
	sort.Strings(sortedTx)
	summary := fmt.Sprintf("%s - %s（%d 笔合并，金额 ¥%s）", scene.DisplayName, maskCompany(company), len(txNos), amt)
	dedup := sha256Hex(strings.Join([]string{string(scene.Code), taxNo, strings.Join(sortedTx, ","), amt, email}, "|"))
	return validationOutcome{
		valid:             true,
		normalizedPayload: c.normalized,
		diffPayload:       sanitizeDiffPayload(c.normalized),
		attachmentIDs:     c.attIDs,
		titleSummary:      clipRunes(summary, 200),
		bizDedupHash:      dedup,
	}
}

// ParsePositiveIntID 严格解析正整数工单 ID（拒绝字符串、布尔、小数、零与负数）。
func ParsePositiveIntID(val any) (int64, bool) {
	if val == nil {
		return 0, false
	}
	switch v := val.(type) {
	case int:
		return int64(v), v > 0
	case int32:
		return int64(v), v > 0
	case int64:
		return v, v > 0
	case json.Number:
		if strings.Contains(v.String(), ".") {
			return 0, false
		}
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

func init() {
	_ = maxInt53
}

func parsePositiveFloat(val any) (float64, string, bool) {
	switch v := val.(type) {
	case string:
		s := strings.TrimSpace(v)
		s = strings.TrimPrefix(s, "¥")
		s = strings.TrimPrefix(s, "￥")
		s = strings.TrimSpace(s)
		if !amountRegex.MatchString(s) {
			return 0, "", false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, s, err == nil && f > 0
	case json.Number:
		s := strings.TrimSpace(v.String())
		if !amountRegex.MatchString(s) {
			return 0, "", false
		}
		f, err := v.Float64()
		return f, s, err == nil && f > 0
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return 0, "", false
		}
		// 检查最多两位小数
		scaled := v * 100
		if math.Abs(scaled-math.Round(scaled)) > 1e-6 {
			return 0, "", false
		}
		s := fmt.Sprintf("%.2f", v)
		return v, s, true
	case int:
		if v <= 0 {
			return 0, "", false
		}
		return float64(v), fmt.Sprintf("%.2f", float64(v)), true
	case int64:
		if v <= 0 {
			return 0, "", false
		}
		return float64(v), fmt.Sprintf("%.2f", float64(v)), true
	default:
		return 0, "", false
	}
}

func parseCanonicalAmount(val any) (string, bool) {
	f, _, ok := parsePositiveFloat(val)
	if !ok || f > 1e11 {
		return "", false
	}
	return fmt.Sprintf("%.2f", f), true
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

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func stringSet(items ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, item := range items {
		m[item] = struct{}{}
	}
	return m
}
