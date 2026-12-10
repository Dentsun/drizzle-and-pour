package contracts_test

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

const maxISO8583Amount = 999999999999

const acquirerContractPath = "../../sims/network-sim/api/acquirer.openapi.yaml"

// servedFrom is the milestone that makes network-sim serve each operation (ADR 0035).
var servedFrom = map[string]string{
	"/v1/acquirer/payment_tokens": "M2",
	"/v1/acquirer/authorizations": "M2",
	"/v1/acquirer/reversals":      "M2",
	"/v1/acquirer/captures":       "M3",
	"/v1/acquirer/refunds":        "M3",
}

func loadAcquirerContract(t *testing.T) *openapi3.T {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromFile(acquirerContractPath)
	if err != nil {
		t.Fatalf("load %s: %v", acquirerContractPath, err)
	}
	return doc
}

// postOperations collects the POST operations. A path whose only operation is a GET (the payout list) is not one of
// them; a path with neither is a mistake.
func postOperations(t *testing.T, doc *openapi3.T) map[string]*openapi3.Operation {
	t.Helper()
	ops := map[string]*openapi3.Operation{}
	for path, item := range doc.Paths.Map() {
		switch {
		case item.Post != nil:
			ops[path] = item.Post
		case item.Get == nil:
			t.Fatalf("%s has no POST or GET operation", path)
		}
	}
	return ops
}

func TestAcquirerContract_IsValidOpenAPI3(t *testing.T) {
	doc := loadAcquirerContract(t)
	if !strings.HasPrefix(doc.OpenAPI, "3.0.") {
		t.Fatalf("openapi = %q, want 3.0.x (oapi-codegen reads 3.0 only reliably)", doc.OpenAPI)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("contract is not valid OpenAPI 3: %v", err)
	}
}

// Proves that Validate checks examples, so a stale example in the contract fails the build.
func TestAcquirerContract_ValidationCatchesBadExample(t *testing.T) {
	const bad = `
openapi: 3.0.3
info: {title: t, version: "1"}
paths:
  /x:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema: {type: object, properties: {code: {type: string, pattern: '^[0-9]{2}$'}}}
              example: {code: "abc"}
`
	doc, err := openapi3.NewLoader().LoadFromData([]byte(bad))
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.Validate(context.Background()); err == nil {
		t.Fatal("Validate accepted an example that violates its schema")
	}
}

func TestAcquirerContract_FiveOperationsEachNamingTheirMilestone(t *testing.T) {
	doc := loadAcquirerContract(t)
	ops := postOperations(t, doc)
	if len(ops) != len(servedFrom) {
		t.Fatalf("got %d paths, want %d", len(ops), len(servedFrom))
	}
	for path, milestone := range servedFrom {
		op, ok := ops[path]
		if !ok {
			t.Errorf("missing %s", path)
			continue
		}
		if got := op.Extensions["x-served-from"]; got != milestone {
			t.Errorf("%s x-served-from = %v, want %s", path, got, milestone)
		}
		if !strings.Contains(op.Description, "milestone "+milestone) {
			t.Errorf("%s description does not name milestone %s", path, milestone)
		}
	}
}

func TestAcquirerContract_MerchantCallsNeedAnAPIKeyAndTokenCallDoesNot(t *testing.T) {
	doc := loadAcquirerContract(t)
	scheme := doc.Components.SecuritySchemes["merchantApiKey"]
	if scheme == nil || scheme.Value.Type != "http" || scheme.Value.Scheme != "bearer" {
		t.Fatalf("merchantApiKey must be an http bearer scheme, got %+v", scheme)
	}
	for path, op := range postOperations(t, doc) {
		secured := len(doc.Security) > 0
		if op.Security != nil {
			secured = len(*op.Security) > 0
		}
		if path == "/v1/acquirer/payment_tokens" && secured {
			t.Errorf("%s is called by the payer and takes no merchant key", path)
		}
		if path != "/v1/acquirer/payment_tokens" && !secured {
			t.Errorf("%s must require the merchant API key", path)
		}
	}
}

func TestAcquirerContract_EveryPostTakesIdempotencyKeyAndTraceparent(t *testing.T) {
	doc := loadAcquirerContract(t)
	for path, op := range postOperations(t, doc) {
		key := op.Parameters.GetByInAndName("header", "Idempotency-Key")
		if key == nil || !key.Required {
			t.Errorf("%s: Idempotency-Key header must be required", path)
		}
		tp := op.Parameters.GetByInAndName("header", "traceparent")
		if tp == nil || tp.Required {
			t.Errorf("%s: traceparent header must be present and optional", path)
		}
		if op.Responses.Value("409") == nil {
			t.Errorf("%s: must document 409 (same key, different request)", path)
		}
	}
}

func TestAcquirerContract_RequestBodiesRejectUnknownFields(t *testing.T) {
	doc := loadAcquirerContract(t)
	for path, op := range postOperations(t, doc) {
		schema := op.RequestBody.Value.Content.Get("application/json").Schema
		if schema.Value.AdditionalProperties.Has == nil || *schema.Value.AdditionalProperties.Has {
			t.Errorf("%s: request body must set additionalProperties: false", path)
		}
	}
}

func TestAcquirerContract_MoneyIsInt64MinorUnits(t *testing.T) {
	doc := loadAcquirerContract(t)
	seen := 0
	walkProperties(doc, func(schema, name string, p *openapi3.Schema) {
		if p.Type.Is("number") {
			t.Errorf("%s.%s is a float: money is int64 minor units", schema, name)
		}
		if !strings.HasSuffix(name, "amount_minor") {
			return
		}
		seen++
		if !p.Type.Is("integer") || p.Format != "int64" || p.Min == nil || *p.Min < 1 {
			t.Errorf("%s.%s must be integer, format int64, minimum 1", schema, name)
		}
		if p.Max == nil || *p.Max != maxISO8583Amount {
			t.Errorf("%s.%s maximum must be %d, the twelve digits of ISO 8583 field 4", schema, name, int64(maxISO8583Amount))
		}
	})
	if seen != 4 {
		t.Fatalf("found %d amount_minor fields, want 4 (token max, authorization, capture, refund)", seen)
	}
}

func TestAcquirerContract_CurrencyIsUppercaseISO4217(t *testing.T) {
	doc := loadAcquirerContract(t)
	seen := 0
	walkProperties(doc, func(schema, name string, p *openapi3.Schema) {
		if name != "currency" {
			return
		}
		seen++
		re, err := regexp.Compile(p.Pattern)
		if p.Pattern == "" || err != nil {
			t.Errorf("%s.currency needs a valid pattern, got %q", schema, p.Pattern)
			return
		}
		if !re.MatchString("USD") || re.MatchString("usd") || re.MatchString("US") {
			t.Errorf("%s.currency pattern %q must accept USD and reject usd and US", schema, p.Pattern)
		}
	})
	if seen != 3 {
		t.Fatalf("found %d currency fields, want 3 (token bounds, authorization, payout)", seen)
	}
}

func TestAcquirerContract_ResponseCodesAreTwoDigitStrings(t *testing.T) {
	doc := loadAcquirerContract(t)
	seen := 0
	walkProperties(doc, func(schema, name string, p *openapi3.Schema) {
		if name != "response_code" {
			return
		}
		seen++
		re, err := regexp.Compile(p.Pattern)
		if !p.Type.Is("string") || err != nil || !re.MatchString("51") || re.MatchString("5") || re.MatchString("051") {
			t.Errorf("%s.response_code must be a string matching exactly two digits, got %q", schema, p.Pattern)
		}
	})
	if seen != 2 {
		t.Fatalf("found %d response_code fields, want 2 (authorization, reversal)", seen)
	}
}

func TestAcquirerContract_TokenBounds(t *testing.T) {
	doc := loadAcquirerContract(t)
	req := doc.Components.Schemas["PaymentTokenRequest"]
	if req == nil {
		t.Fatal("missing PaymentTokenRequest")
	}
	bounds := req.Value.Properties["allowance"]
	if bounds == nil {
		t.Fatal("PaymentTokenRequest needs an allowance object holding the token bounds")
	}
	want := []string{"merchant_id", "checkout_session_id", "max_amount_minor", "currency", "expires_at"}
	have := map[string]bool{}
	for _, r := range bounds.Value.Required {
		have[r] = true
	}
	for _, f := range want {
		if bounds.Value.Properties[f] == nil || !have[f] {
			t.Errorf("token bound %q must be a required property", f)
		}
	}
	if card := req.Value.Properties["card"]; card == nil || card.Value.Properties["number"] == nil || card.Value.Properties["expiry"] == nil {
		t.Error("PaymentTokenRequest.card needs number and expiry")
	}
}

func TestAcquirerContract_AuthorizationDocumentsTokenRejectedWithoutCardMessage(t *testing.T) {
	doc := loadAcquirerContract(t)
	op := postOperations(t, doc)["/v1/acquirer/authorizations"]
	resp := op.Responses.Value("422")
	if resp == nil {
		t.Fatal("authorizations must document 422 token_rejected")
	}
	if !strings.Contains(strings.ToLower(*resp.Value.Description), "no card message") {
		t.Errorf("422 description must say no card message is sent, got %q", *resp.Value.Description)
	}
	if op.Responses.Value("503") == nil {
		t.Error("authorizations must document 503 acquirer_unavailable")
	}
}

func TestAcquirerContract_PaymentTokenCallDocumentsRateLimit(t *testing.T) {
	doc := loadAcquirerContract(t)
	if postOperations(t, doc)["/v1/acquirer/payment_tokens"].Responses.Value("429") == nil {
		t.Error("payment_tokens must document 429 (rate-limited per client and merchant)")
	}
}

func TestAcquirerContract_DuplicateInFlightHasNoErrorCode(t *testing.T) {
	doc := loadAcquirerContract(t)
	for _, v := range doc.Components.Schemas["Error"].Value.Properties["error"].Value.Enum {
		if v == "request_in_progress" {
			t.Error("a duplicate in flight waits for the first reply; it has no error code")
		}
	}
}

func TestAcquirerContract_MerchantIDHasNoLeadingOrTrailingSpace(t *testing.T) {
	doc := loadAcquirerContract(t)
	m := doc.Components.Schemas["MerchantId"].Value
	re, err := regexp.Compile(m.Pattern)
	if m.Pattern == "" || err != nil {
		t.Fatalf("MerchantId needs a valid pattern, got %q", m.Pattern)
	}
	for _, ok := range []string{"shop3", "a", "my shop"} {
		if !re.MatchString(ok) {
			t.Errorf("MerchantId pattern %q must accept %q", m.Pattern, ok)
		}
	}
	for _, bad := range []string{" ", "shop3 ", " shop3"} {
		if re.MatchString(bad) {
			t.Errorf("MerchantId pattern %q must reject %q", m.Pattern, bad)
		}
	}
}

func walkProperties(doc *openapi3.T, visit func(schema, name string, p *openapi3.Schema)) {
	for sname, s := range doc.Components.Schemas {
		var walk func(path string, schema *openapi3.Schema)
		walk = func(path string, schema *openapi3.Schema) {
			for name, p := range schema.Properties {
				visit(path, name, p.Value)
				if p.Ref == "" {
					walk(path+"."+name, p.Value)
				}
			}
		}
		walk(sname, s.Value)
	}
}

const payoutsPath = "/v1/acquirer/payouts"

func TestAcquirerContract_PayoutsIsAMerchantGetWithARequiredDateRange(t *testing.T) {
	doc := loadAcquirerContract(t)
	item := doc.Paths.Value(payoutsPath)
	if item == nil || item.Get == nil {
		t.Fatalf("%s needs a GET operation", payoutsPath)
	}
	if len(item.Operations()) != 1 {
		t.Errorf("%s must be a GET only, got %d operations", payoutsPath, len(item.Operations()))
	}
	op := item.Get
	if op.Security == nil || len(*op.Security) != 1 || (*op.Security)[0]["merchantApiKey"] == nil {
		t.Errorf("%s must be secured by merchantApiKey", payoutsPath)
	}
	for _, name := range []string{"from", "to"} {
		p := op.Parameters.GetByInAndName("query", name)
		if p == nil || !p.Required || p.Schema == nil || !p.Schema.Value.Type.Is("string") || p.Schema.Value.Format != "date" {
			t.Errorf("%s: %s must be a required query parameter of format date", payoutsPath, name)
		}
	}
	if op.Parameters.GetByInAndName("header", "Idempotency-Key") != nil {
		t.Errorf("%s is a read and takes no Idempotency-Key", payoutsPath)
	}
	for _, code := range []string{"200", "400", "401", "503"} {
		if op.Responses.Value(code) == nil {
			t.Errorf("%s must document %s", payoutsPath, code)
		}
	}
	list := op.Responses.Value("200").Value.Content.Get("application/json").Schema
	if list.Ref != "#/components/schemas/PayoutList" {
		t.Errorf("%s 200 must be a PayoutList, got %q", payoutsPath, list.Ref)
	}
}

func TestAcquirerContract_PayoutListsCaptureAndRefundLifecycles(t *testing.T) {
	doc := loadAcquirerContract(t)
	list := doc.Components.Schemas["PayoutList"]
	if list == nil || list.Value.Properties["payouts"] == nil || list.Value.Properties["payouts"].Value.Items.Ref != "#/components/schemas/Payout" {
		t.Fatal("PayoutList needs payouts, an array of Payout")
	}
	payout := doc.Components.Schemas["Payout"]
	if payout == nil {
		t.Fatal("missing Payout")
	}
	required := map[string]bool{}
	for _, r := range payout.Value.Required {
		required[r] = true
	}
	for _, f := range []string{"business_date", "status", "currency", "captures_minor", "refunds_minor", "interchange_minor",
		"fee_minor", "payout_minor", "payout_address", "tx_hash", "capture_lifecycle_ids", "refund_lifecycle_ids"} {
		if payout.Value.Properties[f] == nil || !required[f] {
			t.Errorf("Payout.%s must be a required property", f)
		}
	}
	var statuses []string
	for _, v := range payout.Value.Properties["status"].Value.Enum {
		statuses = append(statuses, fmt.Sprint(v))
	}
	if want := []string{"pending", "sent", "confirmed", "reverted", "no_address", "nothing_due"}; !slices.Equal(statuses, want) {
		t.Errorf("Payout.status enum %v, want %v", statuses, want)
	}
	for _, f := range []string{"captures_minor", "refunds_minor", "interchange_minor", "fee_minor", "payout_minor"} {
		if p := payout.Value.Properties[f].Value; !p.Type.Is("integer") || p.Format != "int64" {
			t.Errorf("Payout.%s must be integer, format int64", f)
		}
	}
	for _, f := range []string{"interchange_minor", "payout_minor"} {
		if payout.Value.Properties[f].Value.Min != nil {
			t.Errorf("Payout.%s may be negative and takes no minimum", f)
		}
	}
	for _, f := range []string{"capture_lifecycle_ids", "refund_lifecycle_ids"} {
		if p := payout.Value.Properties[f].Value; !p.Type.Is("array") || p.Items.Ref != "#/components/schemas/LifecycleId" {
			t.Errorf("Payout.%s must be an array of LifecycleId", f)
		}
	}
}
