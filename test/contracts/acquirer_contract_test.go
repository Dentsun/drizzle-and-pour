package contracts_test

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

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

func postOperations(t *testing.T, doc *openapi3.T) map[string]*openapi3.Operation {
	t.Helper()
	ops := map[string]*openapi3.Operation{}
	for path, item := range doc.Paths.Map() {
		if item.Post == nil {
			t.Fatalf("%s has no POST operation", path)
		}
		ops[path] = item.Post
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
	})
	if seen < 4 {
		t.Fatalf("found %d amount_minor fields, want at least 4 (token max, authorization, capture, refund)", seen)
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
	if seen < 2 {
		t.Fatalf("found %d currency fields, want at least 2 (token bounds, authorization)", seen)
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
	if seen < 2 {
		t.Fatalf("found %d response_code fields, want at least 2 (authorization, reversal)", seen)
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
		t.Error("payment_tokens must document 429 (rate-limited when hosted)")
	}
}

func words(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func requireText(t *testing.T, where, text string, phrases ...string) {
	t.Helper()
	got := words(text)
	for _, p := range phrases {
		if !strings.Contains(got, strings.ToLower(p)) {
			t.Errorf("%s must say %q", where, p)
		}
	}
}

func TestAcquirerContract_IdempotencyScopeStorageAndInFlightRules(t *testing.T) {
	doc := loadAcquirerContract(t)
	rules := []string{
		"one merchant and one operation",
		"allowance.merchant_id",
		"only 2xx replies are stored",
		"never stored",
		"waits for the first request",
	}
	requireText(t, "info.description", doc.Info.Description, rules...)
	requireText(t, "Idempotency-Key parameter", doc.Components.Parameters["IdempotencyKey"].Value.Description, rules...)
	requireText(t, "AcquirerUnavailable", *doc.Components.Responses["AcquirerUnavailable"].Value.Description, "not stored")
	for _, v := range doc.Components.Schemas["Error"].Value.Properties["error"].Value.Enum {
		if v == "request_in_progress" {
			t.Error("a duplicate in flight waits for the first reply; it has no error code")
		}
	}
}

func TestAcquirerContract_TokenIsKeptOnlyAsHashAndInItsStoredReply(t *testing.T) {
	doc := loadAcquirerContract(t)
	op := postOperations(t, doc)["/v1/acquirer/payment_tokens"]
	requireText(t, "payment_tokens description", op.Description,
		"only a hash of the token",
		"deleted together with its key",
		"even after the token is spent",
		"returns the same token")
	if strings.Contains(words(op.Description), "stored only as a hash") {
		t.Error("the stored reply holds the token in the clear, so it is not stored only as a hash")
	}
	bounds := doc.Components.Schemas["TokenBounds"].Value
	requireText(t, "TokenBounds", bounds.Description, "`allowance`")
	requireText(t, "expires_at", bounds.Properties["expires_at"].Value.Description,
		"not in the future", "more than five minutes ahead", "400 invalid_request", "no clamping")
}

func TestAcquirerContract_UnapprovedAuthorizationsHaveDefinedStates(t *testing.T) {
	doc := loadAcquirerContract(t)
	ops := postOperations(t, doc)
	requireText(t, "reversals", ops["/v1/acquirer/reversals"].Description,
		"declined or timed-out", "succeeds with response code `00`", "0410", "503")
	for _, path := range []string{"/v1/acquirer/captures", "/v1/acquirer/refunds"} {
		requireText(t, path, ops[path].Description, "declined or timed-out", "`409 invalid_state`", "that day's clearing file")
	}
	requireText(t, "AcquirerUnavailable", *doc.Components.Responses["AcquirerUnavailable"].Value.Description, "0400", "safe")
}

func TestAcquirerContract_ResponseCodeListIncludesExpiredAndIsOnlyExamples(t *testing.T) {
	doc := loadAcquirerContract(t)
	requireText(t, "info.description", doc.Info.Description, "`54` expired", "for example")
}

func walkProperties(doc *openapi3.T, visit func(schema, name string, p *openapi3.Schema)) {
	for sname, s := range doc.Components.Schemas {
		var walk func(path string, schema *openapi3.Schema)
		walk = func(path string, schema *openapi3.Schema) {
			for name, p := range schema.Properties {
				visit(path, name, p.Value)
				walk(path+"."+name, p.Value)
			}
		}
		walk(sname, s.Value)
	}
}
