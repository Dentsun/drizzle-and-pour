package web_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A transfer of 25.00 to Buyer, one back, a transfer to a sub-account accounts-api does not know, and a card payment by Buyer.
const transferActivity = `{"holds":[],"transactions":[
	{"id":"t1","type":"subaccount_allocate","business_date":"2026-12-06","amount_minor":-2500,"created_at":"2026-12-06T16:00:00Z","subaccount_id":"a1"},
	{"id":"t2","type":"subaccount_return","business_date":"2026-12-06","amount_minor":1000,"created_at":"2026-12-06T15:00:00Z","subaccount_id":"a1"},
	{"id":"t3","type":"subaccount_allocate","business_date":"2026-12-06","amount_minor":-100,"created_at":"2026-12-06T14:00:00Z","subaccount_id":"gone"},
	{"id":"t4","type":"capture","business_date":"2026-12-06","amount_minor":-300,"created_at":"2026-12-06T13:00:00Z","merchant_name":"BOOKS INC","subaccount_id":"a1"}]}`

const buyer = `{"id":"a1","name":"Buyer <b>","status":"active"}`

// nameReads are the reads of one sub-account by id the dashboard has made, as request URIs.
func (f *fakeAccounts) nameReads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "GET /v1/sub-accounts/") && !strings.Contains(c, "/transactions") {
			out = append(out, strings.TrimPrefix(c, "GET "))
		}
	}
	return out
}

func TestTransferNames_TransactionsReadEachUnknownSubaccountOnceByID(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = transferActivity
	g.fake.subDetail["a1"] = buyer
	g.forgetCalls()
	body := g.get("/transactions").Body.String()
	mustContain(t, body, `<span class="name">Moved to Buyer &lt;b&gt;</span>`, `<span class="name">Returned from Buyer &lt;b&gt;</span>`,
		`<span class="name">Moved to a sub-account</span>`, `<span class="name">BOOKS INC</span>`)
	if strings.Contains(body, "<b>") {
		t.Error("a sub-account name must be escaped")
	}
	// Four rows, two transfers to a1 and one to an unknown id: two reads, and never the list, which costs a balance read per row.
	if reads := g.fake.nameReads(); !slices.Equal(reads, []string{"/v1/sub-accounts/a1", "/v1/sub-accounts/gone"}) {
		t.Errorf("name reads %v, want one each for a1 and gone", reads)
	}
	if calls := g.fake.subaccountCalls(); len(calls) != 0 {
		t.Errorf("sub-account list calls %v, want none", calls)
	}
}

func TestTransferNames_AtMostTenReadsAndTheRestKeepThePlainWording(t *testing.T) {
	g := newRig(t)
	var txs []string
	for i := 1; i <= 12; i++ {
		id := fmt.Sprintf("x%02d", i)
		g.fake.subDetail[id] = fmt.Sprintf(`{"id":%q,"name":"Name %s","status":"active"}`, id, id)
		txs = append(txs, fmt.Sprintf(`{"id":"t%d","type":"subaccount_allocate","business_date":"2026-12-06","amount_minor":-100,"created_at":"2026-12-06T%02d:00:00Z","subaccount_id":%q}`, i, 23-i, id))
	}
	g.fake.activity[""] = `{"holds":[],"transactions":[` + strings.Join(txs, ",") + `]}`
	g.forgetCalls()
	body := g.get("/transactions").Body.String()
	if n := len(g.fake.nameReads()); n != 10 {
		t.Errorf("%d name reads, want the cap of 10", n)
	}
	mustContain(t, body, "Moved to Name x01", "Moved to Name x10")
	if n := strings.Count(body, "Moved to a sub-account"); n != 2 {
		t.Errorf("%d rows keep the plain wording, want the 2 past the cap", n)
	}
}

func TestTransferNames_AFailedReadKeepsThePlainWording(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = transferActivity
	g.fake.subDown = true
	rec := g.get("/transactions")
	if rec.Code != 200 {
		t.Fatalf("got %d, want the page", rec.Code)
	}
	mustContain(t, rec.Body.String(), `<span class="name">Moved to a sub-account</span>`, `<span class="name">Returned from a sub-account</span>`)
	if reads := g.fake.nameReads(); len(reads) != 2 {
		t.Errorf("name reads %v, want one try each for a1 and gone", reads)
	}
}

func TestTransferNames_OnlyTransfersTheFilterShowsAreRead(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = transferActivity
	g.fake.subDetail["a1"] = buyer
	g.forgetCalls()
	g.get("/transactions?filter=refunds")
	g.get("/transactions?filter=hold")
	if reads := g.fake.nameReads(); len(reads) != 0 {
		t.Errorf("name reads %v, want none: those filters show no transfer", reads)
	}
}

func TestTransferNames_AccountPageUsesTheShelfAndReadsOnlyOthersByID(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = `{"holds":[],"transactions":[
		{"id":"t1","type":"subaccount_allocate","business_date":"2026-12-06","amount_minor":-2500,"created_at":"2026-12-06T16:00:00Z","subaccount_id":"a1"}]}`
	g.fake.subaccounts[""] = `{"subaccounts":[` + buyer + `]}`
	g.forgetCalls()
	mustContain(t, g.get("/account").Body.String(), `<span class="name">Moved to Buyer &lt;b&gt;</span>`)
	if reads := g.fake.nameReads(); len(reads) != 0 {
		t.Errorf("name reads %v, want none: Buyer is on the shelf", reads)
	}

	// Nine sub-accounts, newest first: the shelf holds a9 to a4, so a transfer to a1 is read by id, not through the list.
	g.fake.subaccounts[""] = manySubaccounts(9)
	g.fake.subDetail["a1"] = `{"id":"a1","name":"Sub 001","status":"active"}`
	g.fake.activity[""] = `{"holds":[],"transactions":[
		{"id":"t1","type":"subaccount_return","business_date":"2026-12-06","amount_minor":500,"created_at":"2026-12-06T16:00:00Z","subaccount_id":"a1"}]}`
	g.forgetCalls()
	mustContain(t, g.get("/account").Body.String(), `<span class="name">Returned from Sub 001</span>`)
	if reads := g.fake.nameReads(); !slices.Equal(reads, []string{"/v1/sub-accounts/a1"}) {
		t.Errorf("name reads %v, want one for a1", reads)
	}
	if calls := g.fake.subaccountCalls(); len(calls) != 1 {
		t.Errorf("list calls %v, want only the shelf's", calls)
	}
}

// Only the rows the page shows (six, in its order) are named: the oldest-first order reads for the oldest transfers.
func TestTransferNames_AccountPageReadsForTheRowsItShows(t *testing.T) {
	g := newRig(t)
	var txs []string
	for i := 1; i <= 8; i++ { // newest first, each to its own sub-account
		id := fmt.Sprintf("y%d", i)
		g.fake.subDetail[id] = fmt.Sprintf(`{"id":%q,"name":"Name %s","status":"active"}`, id, id)
		txs = append(txs, fmt.Sprintf(`{"id":"t%d","type":"subaccount_allocate","business_date":"2026-12-06","amount_minor":-100,"created_at":"2026-12-06T%02d:00:00Z","subaccount_id":%q}`, i, 17-i, id))
	}
	g.fake.activity[""] = `{"holds":[],"transactions":[` + strings.Join(txs, ",") + `]}`
	g.forgetCalls()
	mustContain(t, g.get("/account").Body.String(), "Moved to Name y1", "Moved to Name y6")
	if n := len(g.fake.nameReads()); n != 6 {
		t.Errorf("%d name reads, want 6 for the 6 rows shown", n)
	}
	g.forgetCalls()
	mustContain(t, g.get("/account?order=oldest").Body.String(), "Moved to Name y8", "Moved to Name y3")
	if n := len(g.fake.nameReads()); n != 6 {
		t.Errorf("%d name reads, want 6 for the 6 oldest rows", n)
	}
}

func TestTransferNames_NoTransfers_ReadNothing(t *testing.T) {
	g := newRig(t)
	g.fake.activity[""] = `{"holds":[],"transactions":[
		{"id":"t4","type":"capture","business_date":"2026-12-06","amount_minor":-300,"created_at":"2026-12-06T13:00:00Z","merchant_name":"BOOKS INC","subaccount_id":"a1"}]}`
	g.forgetCalls()
	mustContain(t, g.get("/transactions").Body.String(), "BOOKS INC")
	if reads := g.fake.nameReads(); len(reads) != 0 {
		t.Errorf("name reads %v, want none: a card payment names its merchant", reads)
	}
}

func TestTransferNames_SubaccountPageNamesItsOwnTransfersWithoutAnotherRead(t *testing.T) {
	g := agentRig(t)
	g.fake.subActivity["a1"] = `{"holds":[],"transactions":[
		{"id":"t2","type":"subaccount_allocate","business_date":"2026-12-05","amount_minor":10000,"created_at":"2026-12-05T11:12:00Z","subaccount_id":"a1"},
		{"id":"t3","type":"subaccount_return","business_date":"2026-12-05","amount_minor":-500,"created_at":"2026-12-05T11:00:00Z","subaccount_id":"a1"}]}`
	g.forgetCalls()
	mustContain(t, g.get("/sub-accounts/a1").Body.String(), `<span class="name">Moved to Shopping agent</span>`, `<span class="name">Returned from Shopping agent</span>`)
	if reads := g.fake.nameReads(); !slices.Equal(reads, []string{"/v1/sub-accounts/a1"}) { // the page's own read
		t.Errorf("name reads %v, want only the page's own sub-account", reads)
	}
	if calls := g.fake.subaccountCalls(); len(calls) != 0 {
		t.Errorf("list calls %v, want none", calls)
	}
}
