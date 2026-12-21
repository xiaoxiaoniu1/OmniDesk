package ticket

// 同一份有序规则同时定义字段白名单和校验顺序。Bug 补充时只校验本次提供的字段。
type fieldRule struct {
	name               string
	kind               fieldKind
	required           bool
	maxRunes           int
	minItems, maxItems int
	mediaPrefix        string
}

type fieldKind uint8

const (
	textField fieldKind = iota
	taxField
	amountField
	emailField
	listField
	formatField
	attachmentField
)

func requiredText(name string, limit int) fieldRule {
	return fieldRule{name: name, required: true, maxRunes: limit}
}
func optionalText(name string, limit int) fieldRule {
	return fieldRule{name: name, maxRunes: limit}
}
func images(name string, required bool) fieldRule {
	return fieldRule{name: name, kind: attachmentField, required: required, mediaPrefix: "image/", maxItems: 10}
}
func videos(name string) fieldRule {
	return fieldRule{name: name, kind: attachmentField, mediaPrefix: "video/", maxItems: 10}
}
func formats(required bool) fieldRule {
	return fieldRule{name: "invoice_formats", kind: formatField, required: required, minItems: 1, maxItems: 3, maxRunes: 16}
}

func invoiceFields(extra ...fieldRule) []fieldRule {
	return append([]fieldRule{
		requiredText("company_name", 128),
		{name: "tax_no", kind: taxField, required: true, maxRunes: 20},
		{name: "invoice_amount", kind: amountField, required: true},
		{name: "email", kind: emailField, required: true, maxRunes: 128},
		formats(true),
		optionalText("special_notes", 500),
	}, extra...)
}

var sceneFields = map[SceneCode][]fieldRule{
	SceneBugGeneral: {
		requiredText("ticket_title", 150),
		requiredText("problem_description", 1000),
		optionalText("module_name", 50),
		optionalText("reproduction_steps", 1000),
		optionalText("expected_result", 500),
		optionalText("occurrence_time", 100),
		optionalText("occurrence_frequency", 100),
		{name: "attempted_solutions", kind: listField, minItems: 1, maxItems: 10, maxRunes: 300},
		images("original_image_list", false),
		videos("original_video_list"),
		images("effect_image_list", false),
		videos("effect_video_list"),
		optionalText("contact", 200),
		optionalText("additional_information", 1000),
		{name: "keywords", kind: listField, minItems: 1, maxItems: 20, maxRunes: 50},
	},
	SceneInvoiceReissue: {
		requiredText("original_invoice_no", 64),
		requiredText("original_company_name", 128),
		{name: "original_tax_no", kind: taxField, maxRunes: 20},
		images("original_invoice_image_list", true),
		requiredText("target_company_name", 128),
		{name: "target_tax_no", kind: taxField, required: true, maxRunes: 20},
		{name: "invoice_amount", kind: amountField, required: true},
		requiredText("reissue_reason", 500),
		{name: "email", kind: emailField, required: true, maxRunes: 128},
		optionalText("special_notes", 500),
	},
	SceneInvoiceResend: {
		optionalText("invoice_no", 64),
		optionalText("company_name", 128),
		{name: "invoice_amount", kind: amountField},
		{name: "email", kind: emailField, required: true, maxRunes: 128},
		requiredText("resend_reason", 500),
		formats(false),
		images("invoice_image_list", false),
	},
	SceneInvoiceVatSpecial:     invoiceFields(images("order_receipt_image_list", true)),
	SceneInvoicePublicTransfer: invoiceFields(images("transfer_image_list", true)),
	SceneInvoiceStuck:          invoiceFields(images("progress_image_list", true)),
	SceneInvoiceHarmony:        invoiceFields(requiredText("order_no", 128), images("order_image_list", false)),
	SceneInvoiceMerge: invoiceFields(
		fieldRule{name: "transaction_nos", kind: listField, required: true, minItems: 2, maxItems: 50, maxRunes: 128},
		images("order_image_list", false),
	),
}
