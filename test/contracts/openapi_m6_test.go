package contracts_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

const (
	bankSimContractPath  = "../../sims/bank-sim/api/bank-sim.openapi.yaml"
	accountsContractPath = "../../services/accounts-api/api/openapi.yaml"
)

func loadContract(t *testing.T, path string) *openapi3.T {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromFile(path)
	if err != nil {
		t.Fatalf("load %s: %v", path, err)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.0.") {
		t.Fatalf("%s: openapi = %q, want 3.0.x (oapi-codegen reads 3.0 only reliably)", path, doc.OpenAPI)
	}
	// Validate also checks every example against its schema, so a stale example fails here.
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("%s is not valid OpenAPI 3: %v", path, err)
	}
	return doc
}

func operation(t *testing.T, doc *openapi3.T, path, method string) *openapi3.Operation {
	t.Helper()
	item := doc.Paths.Find(path)
	if item == nil {
		t.Fatalf("missing path %s", path)
	}
	op := item.GetOperation(method)
	if op == nil {
		t.Fatalf("%s has no %s operation", path, method)
	}
	return op
}

func requireResponses(t *testing.T, op *openapi3.Operation, name string, codes ...string) {
	t.Helper()
	for _, c := range codes {
		if op.Responses.Value(c) == nil {
			t.Errorf("%s must document %s", name, c)
		}
	}
}

// Every JSON body of the named operations ("METHOD /path"; none named means all) carries an example, so Validate
// checks the documented shapes.
func requireExamples(t *testing.T, doc *openapi3.T, only ...string) {
	t.Helper()
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			name := method + " " + path
			if len(only) > 0 && !slices.Contains(only, name) {
				continue
			}
			if op.RequestBody != nil {
				if mt := op.RequestBody.Value.Content.Get("application/json"); mt != nil && mt.Example == nil && len(mt.Examples) == 0 {
					t.Errorf("%s: request body has no example", name)
				}
			}
			for code, r := range op.Responses.Map() {
				if r.Value == nil {
					continue
				}
				if mt := r.Value.Content.Get("application/json"); mt != nil && mt.Example == nil && len(mt.Examples) == 0 && r.Ref == "" {
					t.Errorf("%s %s: response has no example", name, code)
				}
			}
		}
	}
}

func TestOpenAPI_BankSimContractValid(t *testing.T) {
	doc := loadContract(t, bankSimContractPath)
	requireExamples(t, doc)

	wantOps := map[string]string{
		"/v1/transfers":         "POST",
		"/v1/transfers/{id}":    "GET",
		"/v1/returns":           "POST",
		"/v1/debits":            "POST",
		"/v1/statements/{date}": "GET",
		"/v1/faults":            "PUT",
	}
	if got := doc.Paths.Len(); got != len(wantOps) {
		t.Fatalf("got %d paths, want %d", got, len(wantOps))
	}
	for path, method := range wantOps {
		operation(t, doc, path, method)
	}

	// A transfer and a debit are keyed by the caller; a return is keyed by its own return_id.
	for _, path := range []string{"/v1/transfers", "/v1/debits"} {
		op := operation(t, doc, path, "POST")
		key := op.Parameters.GetByInAndName("header", "Idempotency-Key")
		if key == nil || !key.Required {
			t.Errorf("%s: Idempotency-Key header must be required", path)
		}
		requireResponses(t, op, path, "400", "409")
	}
	if operation(t, doc, "/v1/returns", "POST").Parameters.GetByInAndName("header", "Idempotency-Key") != nil {
		t.Error("/v1/returns is keyed by return_id and takes no Idempotency-Key")
	}

	requireResponses(t, operation(t, doc, "/v1/debits", "POST"), "debits", "201", "422", "503")
	requireResponses(t, operation(t, doc, "/v1/returns", "POST"), "returns", "201", "404", "409")
	requireResponses(t, operation(t, doc, "/v1/transfers/{id}", "GET"), "transfer read", "200", "400", "404")
	requireResponses(t, operation(t, doc, "/v1/statements/{date}", "GET"), "statements", "200", "400")
	requireResponses(t, operation(t, doc, "/v1/faults", "PUT"), "faults", "200", "400")
}

func TestOpenAPI_BankSimContractMoneyIsInt64Cents(t *testing.T) {
	doc := loadContract(t, bankSimContractPath)
	seen := 0
	walkProperties(doc, func(schema, name string, p *openapi3.Schema) {
		if p.Type.Is("number") {
			t.Errorf("%s.%s is a float: money is int64 minor units", schema, name)
		}
		if !strings.HasSuffix(name, "_minor") {
			return
		}
		seen++
		if !p.Type.Is("integer") || p.Format != "int64" {
			t.Errorf("%s.%s must be integer, format int64", schema, name)
		}
	})
	if seen == 0 {
		t.Fatal("no *_minor fields found")
	}

	// Amounts a caller sends are positive; the statement's balance and signed entries may be zero or negative.
	for _, name := range []string{"TransferRequest", "DebitRequest"} {
		s := doc.Components.Schemas[name]
		if s == nil {
			t.Fatalf("missing schema %s", name)
		}
		p := s.Value.Properties["amount_minor"]
		if p == nil || p.Value.Min == nil || *p.Value.Min < 1 {
			t.Errorf("%s.amount_minor must have minimum 1", name)
		}
	}
}

func TestOpenAPI_BankSimContractFaultsAndStatementShape(t *testing.T) {
	doc := loadContract(t, bankSimContractPath)

	faults := doc.Components.Schemas["Faults"]
	if faults == nil {
		t.Fatal("missing schema Faults")
	}
	for name, typ := range map[string]string{"slow_ms": "integer", "duplicate_webhook": "boolean", "debit_failures": "integer"} {
		p := faults.Value.Properties[name]
		if p == nil || !p.Value.Type.Is(typ) {
			t.Errorf("Faults.%s must be %s", name, typ)
		}
	}
	if faults.Value.AdditionalProperties.Has == nil || *faults.Value.AdditionalProperties.Has {
		t.Error("Faults must set additionalProperties: false")
	}

	st := doc.Components.Schemas["Statement"]
	if st == nil {
		t.Fatal("missing schema Statement")
	}
	for _, f := range []string{"business_date", "closing_balance_minor", "entries"} {
		if st.Value.Properties[f] == nil {
			t.Errorf("Statement.%s missing", f)
		}
	}
	if len(st.Value.Required) != 3 {
		t.Errorf("Statement requires %v, want business_date, closing_balance_minor, entries", st.Value.Required)
	}
}

func TestOpenAPI_AccountsWebhookContractValid(t *testing.T) {
	doc := loadContract(t, accountsContractPath)
	requireExamples(t, doc, "POST /v1/webhooks/bank", "PATCH /v1/accounts/{id}", "GET /v1/accounts/{id}/deposit-address")

	op := operation(t, doc, "/v1/webhooks/bank", "POST")
	requireResponses(t, op, "POST /v1/webhooks/bank", "200", "400", "401", "422")

	// The bank signs with a shared secret; a bearer token is not what it presents.
	scheme := doc.Components.SecuritySchemes["bankSignature"]
	if scheme == nil || scheme.Value.Type != "apiKey" || scheme.Value.In != "header" || scheme.Value.Name != "X-Drizzle-Signature" {
		t.Fatalf("bankSignature must be an apiKey in header X-Drizzle-Signature, got %+v", scheme)
	}
	if op.Security == nil || len(*op.Security) != 1 {
		t.Fatalf("the webhook must name only bankSignature, got %v", op.Security)
	}
	if _, ok := (*op.Security)[0]["bankSignature"]; !ok {
		t.Errorf("the webhook must name bankSignature, got %v", (*op.Security)[0])
	}

	body := doc.Components.Schemas["BankWebhook"]
	if body == nil || len(body.Value.OneOf) != 2 || body.Value.Discriminator == nil || body.Value.Discriminator.PropertyName != "type" {
		t.Fatalf("BankWebhook must be a oneOf of deposit and return discriminated by type, got %+v", body)
	}

	applied := doc.Components.Schemas["BankWebhookResult"]
	if applied == nil {
		t.Fatal("missing schema BankWebhookResult")
	}
	var got []string
	for _, v := range applied.Value.Properties["status"].Value.Enum {
		got = append(got, v.(string))
	}
	if strings.Join(got, ",") != "applied,duplicate" {
		t.Errorf("BankWebhookResult.status = %v, want applied, duplicate", got)
	}
}

func TestOpenAPI_AccountsModeAndDepositAddressContractValid(t *testing.T) {
	doc := loadContract(t, accountsContractPath)

	patch := operation(t, doc, "/v1/accounts/{id}", "PATCH")
	requireResponses(t, patch, "PATCH /v1/accounts/{id}", "200", "400", "401", "403", "404", "422")
	if !strings.Contains(strings.ToLower(patch.Description), "customer token only") {
		t.Error("PATCH description must say a client token is refused (403)")
	}

	addr := operation(t, doc, "/v1/accounts/{id}/deposit-address", "GET")
	requireResponses(t, addr, "GET deposit-address", "200", "401", "404")
	if !strings.Contains(addr.Description, "usd") {
		t.Error("deposit-address description must say it is 404 in usd mode")
	}
}

// Allowance reads the account. The read changes by one additive boolean and keeps every other field.
func TestOpenAPI_AccountsAccountReadChangesOnlyByOverdrawn(t *testing.T) {
	doc := loadContract(t, accountsContractPath)
	account := doc.Components.Schemas["Account"].Value

	want := map[string]string{
		"id": "string", "customer_id": "string", "currency": "string", "mode": "string", "status": "string",
		"funding_source": "string", "posted_minor": "integer", "held_minor": "integer", "available_minor": "integer",
		"overdrawn": "boolean",
	}
	if len(account.Properties) != len(want) {
		t.Errorf("Account has %d properties, want %d", len(account.Properties), len(want))
	}
	for name, typ := range want {
		p := account.Properties[name]
		if p == nil || !p.Value.Type.Is(typ) {
			t.Errorf("Account.%s must be %s", name, typ)
			continue
		}
		if strings.HasSuffix(name, "_minor") && p.Value.Format != "int64" {
			t.Errorf("Account.%s must stay int64", name)
		}
	}
	required := map[string]bool{}
	for _, r := range account.Required {
		required[r] = true
	}
	for name := range want {
		if !required[name] {
			t.Errorf("Account.%s must be required", name)
		}
	}
}

// The dashboard reads the three balance figures from one route; each is a required int64 and the route is customer only.
func TestOpenAPI_AccountsBalanceSummaryContract(t *testing.T) {
	doc := loadContract(t, accountsContractPath)
	requireExamples(t, doc, "GET /v1/accounts/{id}/balance-summary")

	op := operation(t, doc, "/v1/accounts/{id}/balance-summary", "GET")
	requireResponses(t, op, "GET balance-summary", "200", "401", "403", "404", "503")
	if !strings.Contains(strings.ToLower(op.Description), "customer token only") {
		t.Error("balance-summary description must say a client token is refused (403)")
	}

	summary := doc.Components.Schemas["BalanceSummary"]
	if summary == nil {
		t.Fatal("missing schema BalanceSummary")
	}
	want := map[string]string{"currency": "string", "available_minor": "integer", "total_minor": "integer", "pending_minor": "integer", "subaccount_count": "integer"}
	if len(summary.Value.Properties) != len(want) || len(summary.Value.Required) != len(want) {
		t.Errorf("BalanceSummary has %d properties and requires %v, want exactly %v, all required", len(summary.Value.Properties), summary.Value.Required, want)
	}
	for name, typ := range want {
		p := summary.Value.Properties[name]
		if p == nil || !p.Value.Type.Is(typ) {
			t.Errorf("BalanceSummary.%s must be %s", name, typ)
			continue
		}
		if strings.HasSuffix(name, "_minor") && p.Value.Format != "int64" {
			t.Errorf("BalanceSummary.%s must be int64", name)
		}
	}
}
