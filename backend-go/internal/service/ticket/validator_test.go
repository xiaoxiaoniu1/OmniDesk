package ticket

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
)

func TestRequiredFieldsByScene(t *testing.T) {
	common := "company_name,tax_no,invoice_amount,email,invoice_formats,"
	tests := map[SceneCode]string{
		SceneBugGeneral:            "ticket_title,problem_description",
		SceneInvoiceReissue:        "original_invoice_no,original_company_name,original_invoice_image_list,target_company_name,target_tax_no,invoice_amount,reissue_reason,email",
		SceneInvoiceResend:         "email,resend_reason",
		SceneInvoiceVatSpecial:     common + "order_receipt_image_list",
		SceneInvoicePublicTransfer: common + "transfer_image_list",
		SceneInvoiceHarmony:        common + "order_no",
		SceneInvoiceMerge:          common + "transaction_nos",
		SceneInvoiceStuck:          common + "progress_image_list",
	}
	if len(sceneFields) != len(tests) || len(AllScenes()) != len(tests) {
		t.Fatal("missing scene rules")
	}
	for code, want := range tests {
		t.Run(string(code), func(t *testing.T) {
			t.Parallel()
			_, res := validateFields(nil, ActorContext{}, code, nil, false)
			if res == nil || res.ErrorCode != "MISSING_REQUIRED_FIELD" || strings.Join(res.MissingFields, ",") != want || res.Field != res.MissingFields[0] {
				t.Fatalf("missing fields=%+v", res)
			}
		})
	}
}

func TestOrderedFieldErrorsAndBugPatchRules(t *testing.T) {
	input := map[string]any{
		"z": true, "a": 1, "ticket_title": "待补充", "keywords": []any{true},
		"original_video_list": []string{"https://invalid.example/video"}, "module_name": "  ",
	}
	_, res := validateFields(nil, ActorContext{}, SceneBugGeneral, input, false)
	if res == nil || res.ErrorCode != "VALIDATION_FAILED" || res.Field != "problem_description" {
		t.Fatalf("validation=%+v", res)
	}
	var got []string
	for _, problem := range res.InvalidFields {
		got = append(got, problem.Field)
	}
	want := []string{"a", "z", "ticket_title", "module_name", "original_video_list", "keywords"}
	if !slices.Equal(got, want) {
		t.Fatalf("invalid fields=%v", got)
	}

	for _, tc := range []struct {
		input map[string]any
		code  string
	}{
		{map[string]any{"work_order_id": 1, "ticket_title": nil}, "EMPTY_UPDATE"},
		{map[string]any{"work_order_id": 1, "ticket_title": " "}, "INVALID_FIELD"},
		{map[string]any{"work_order_id": 1, "keywords": []string{}}, "INVALID_FIELD"},
		{map[string]any{"work_order_id": 1, "module_name": strings.Repeat("中", 51)}, "INVALID_FIELD"},
		{map[string]any{"work_order_id": 1, "invoice_no": "001"}, "INVALID_FIELD"},
	} {
		_, failure := validateFields(nil, ActorContext{}, SceneBugGeneral, tc.input, true)
		if failure == nil || failure.ErrorCode != tc.code {
			t.Fatalf("expected %s, got %+v", tc.code, failure)
		}
	}
}

func TestInvoiceCanonicalizationAndAudit(t *testing.T) {
	input := map[string]any{"company_name": "测试公司", "tax_no": "91310000ma1fl8888a", "invoice_amount": " ￥ 12.3 ",
		"email": " User@Example.org ", "invoice_formats": []any{"pdf", "PDF", "ofd"}, "transaction_nos": []string{" b ", "a", "a"}}
	scene, _ := ParseScene("invoice.merge")
	fields, invalid := validateFields(nil, ActorContext{}, scene.Code, input, false)
	if invalid != nil {
		t.Fatal(invalid)
	}
	if fields["invoice_amount"] != "12.30" || fields["email"] != "user@example.org" || fields["tax_no"] != "91310000MA1FL8888A" || !slices.Equal(fields["invoice_formats"].([]string), []string{"PDF", "OFD"}) {
		t.Fatal("invoice normalization failed")
	}
	data, err := encodePayload(scene, fields, fields)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(data.diffJSON, "@") || !strings.Contains(data.diffJSON, "9131****8A") || data.attachmentJSON != "[]" {
		t.Fatal("audit masking or empty attachment encoding failed")
	}
	input["transaction_nos"] = []string{"a", "b"}
	reordered, invalid := validateFields(nil, ActorContext{}, scene.Code, input, false)
	if invalid != nil {
		t.Fatal(invalid)
	}
	other, err := encodePayload(scene, reordered, reordered)
	if err != nil || other.dedupHash != data.dedupHash || !slices.Equal(fields["transaction_nos"].([]string), []string{"b", "a"}) {
		t.Fatal("dedup must ignore transaction order without changing payload order")
	}
	for key, bad := range map[string]any{"tax_no": "short", "email": "foo@bar", "invoice_formats": []string{"doc"}, "invoice_amount": json.Number("1.234"), "transaction_nos": []string{"a", " a "}} {
		previous := input[key]
		input[key] = bad
		_, invalid := validateFields(nil, ActorContext{}, scene.Code, input, false)
		if invalid == nil || invalid.Field != key || invalid.ErrorCode != "INVALID_FIELD" {
			t.Fatalf("expected invalid %s, got %+v", key, invalid)
		}
		input[key] = previous
	}
}

func TestIDAndAmountBoundaries(t *testing.T) {
	for _, bad := range []any{"1", 0, -1, false, 1.5, math.NaN(), math.Inf(1), float64(1 << 53), json.Number("1.0"), json.Number("1e2"), json.Number("9223372036854775808")} {
		if _, ok := ParsePositiveIntID(bad); ok {
			t.Errorf("accepted ID %v", bad)
		}
	}
	if id, ok := ParsePositiveIntID(json.Number("9223372036854775807")); !ok || id != math.MaxInt64 {
		t.Fatal("lost precision")
	}
	for _, bad := range []any{0, -1, 1.0001, 1e-12, "1.234", "1e2", "100000000000.01", math.NaN(), math.Inf(1)} {
		if _, ok := parseCanonicalAmount(bad); ok {
			t.Errorf("accepted amount %v", bad)
		}
	}
	for _, value := range []any{"¥0.01", json.Number("1.10"), int64(1), 1e11} {
		if _, ok := parseCanonicalAmount(value); !ok {
			t.Errorf("rejected amount %v", value)
		}
	}
}
