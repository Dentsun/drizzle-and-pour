//go:build e2e

package e2e

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/test/e2e/harness"
)

// The same-card burst measured at card-auth's production budgets: twenty $5.00 taps on $5.00, read back from Tempo.
// These are reports, not gates on latency: they assert only what must hold at any speed.

const (
	// The budgets are card-auth's config defaults, which hold because requireProductionBudgets skips when any is set.
	burstHeader = "burst report: deadline=80ms policy=20ms ledger=30ms mark=20ms taps=%d"
	// traceStableFor is longer than the SDK's 5 s batch delay, so a trace unchanged for it has every service's spans.
	traceStableFor = 6 * time.Second
	// burstReadBudget bounds reading all twenty traces, so the run stays inside go test's 25 m timeout.
	burstReadBudget = 10 * time.Minute
)

var budgetVars = []string{"DRIZZLE_CARD_AUTH_DEADLINE", "DRIZZLE_CARD_AUTH_POLICY_BUDGET", "DRIZZLE_CARD_AUTH_LEDGER_BUDGET", "DRIZZLE_CARD_AUTH_MARK_BUDGET"}

// requireProductionBudgets skips unless the harness started card-auth from this environment with no budget set.
func requireProductionBudgets(t *testing.T) {
	t.Helper()
	if os.Getenv(harness.ExternalEnv) == "1" {
		t.Skip(harness.ExternalEnv + "=1: card-auth's budgets come from Compose, not from this environment")
	}
	for _, v := range budgetVars {
		if os.Getenv(v) != "" {
			t.Skipf("%s is set (make test-e2e's roomy budgets): run the burst report alone, without it", v)
		}
	}
}

type tapTrace struct {
	step  harness.Step
	spans []harness.Span // nil when the trace was not read in time
}

type burstRun struct {
	cust     harness.Customer
	baseline map[string]time.Duration // "<service> <span name>" to its duration on a warm tap
	taps     []tapTrace
	done     bool
}

var (
	burstOnce sync.Once
	burst     burstRun
)

// sameCardBurst runs the burst and reads its traces once for both report tests. A t.Fatal inside the once still marks
// it done, so done tells the second test whether there is anything to report.
func sameCardBurst(t *testing.T) *burstRun {
	t.Helper()
	requireTracing(t)
	requireProductionBudgets(t)
	burstOnce.Do(func() { runBurst(t, &burst) })
	if !burst.done {
		t.Fatal("the burst did not finish in an earlier test: see that test's log")
	}
	return &burst
}

func runBurst(t *testing.T, b *burstRun) {
	// Warm baseline: an approval, then a ledger refusal, which also releases policy's reservation as a burst 51 does.
	_, bc := funded(t, 10000)
	var base [][]harness.Span
	for _, tap := range []struct {
		amount int64
		want   string
	}{{450, "00"}, {10000, "51"}} {
		o := stack.Authorize(t, bc, tap.amount, coffeeShop)
		if o.ResponseCode != tap.want {
			t.Fatalf("baseline tap of %d answered %q, want %s", tap.amount, o.ResponseCode, tap.want)
		}
		base = append(base, readTapTrace(t, o.LifecycleID, false))
	}
	b.baseline = baselineOf(t, base...)

	var c harness.Card
	b.cust, c = funded(t, 500)
	res := stack.Scenario(t, "race-last-funds", map[string]any{"card": asCard(c)})
	t.Logf(burstHeader, len(res.Steps))
	deadline := time.Now().Add(burstReadBudget)
	for _, st := range res.Steps {
		tt := tapTrace{step: st}
		if time.Now().Before(deadline) {
			tt.spans = readTapTrace(t, st.LifecycleID, codeOf(st) == "91" || codeOf(st) == "empty")
		}
		b.taps = append(b.taps, tt)
		t.Log(tapLine(tt, b.baseline))
	}
	b.done = true
}

func TestAuth_SameCardBurst_LockWaitReport(t *testing.T) {
	b := sameCardBurst(t)
	counts := map[string]int{}
	parts := map[string][]time.Duration{}
	waits := map[string]map[string]time.Duration{} // service, statement: summed excess over the baseline
	for _, tt := range b.taps {
		counts[codeOf(tt.step)]++
		if tt.spans == nil {
			t.Errorf("%s: trace not read within %s", tt.step.Name, burstReadBudget)
			continue
		}
		root, _ := rootOf(tt.spans)
		parts["total"] = append(parts["total"], root.Duration())
		for _, k := range callsOf(tt.spans, b.baseline) {
			parts[k.method+" client"] = append(parts[k.method+" client"], k.client.Duration())
			if !k.reached {
				continue
			}
			parts[k.method+" server"] = append(parts[k.method+" server"], k.server.Duration())
			parts[k.method+" pg.acquire"] = append(parts[k.method+" pg.acquire"], k.acquire)
			parts[k.method+" statements"] = append(parts[k.method+" statements"], k.stmts-k.rowWait)
			if !k.cut { // a cut wait is only a lower bound
				parts[k.method+" row wait"] = append(parts[k.method+" row wait"], k.rowWait)
			}
			if diff := k.server.Duration() - k.acquire - k.stmts; diff.Abs() > time.Millisecond {
				t.Errorf("%s %s: server span %s but pg.acquire + statements %s: %s unaccounted, largest gap %s",
					tt.step.Name, k.method, ms(k.server.Duration()), ms(k.acquire+k.stmts), ms(diff), largestGap(k.server, k.pgs))
			}
		}
		for _, s := range tt.spans {
			if isStatement(s) {
				if waits[s.Service] == nil {
					waits[s.Service] = map[string]time.Duration{}
				}
				waits[s.Service][s.Name] += harness.Excess(s.Duration(), b.baseline[s.Service+" "+s.Name])
			}
		}
	}

	t.Logf(burstHeader, len(b.taps))
	for _, name := range sortedKeys(parts) {
		d := slices.Sorted(slices.Values(parts[name]))
		t.Logf("  %-24s p50 %8s  max %8s  (n=%d)", name, ms(d[(len(d)-1)/2]), ms(d[len(d)-1]), len(d))
	}
	for _, svc := range sortedKeys(waits) {
		top, most := "", time.Duration(-1)
		for _, name := range sortedKeys(waits[svc]) {
			if w := waits[svc][name]; w > most {
				top, most = name, w
			}
		}
		t.Logf("  waiting statement in %s: %s, %s summed over the baseline", svc, top, ms(most))
	}
	t.Logf("  codes: 00=%d 51=%d 91=%d empty=%d other=%d", counts["00"], counts["51"], counts["91"], counts["empty"],
		len(b.taps)-counts["00"]-counts["51"]-counts["91"]-counts["empty"])

	if counts["00"] > 1 {
		t.Errorf("%d approvals on funds for one", counts["00"])
	}
	harness.Eventually(t, fmt.Sprintf("%d holds once the void loop has run", counts["00"]), 15*time.Second, func() bool {
		return len(stack.Holds(t, b.cust)) == counts["00"]
	})
	wantBalance(t, b.cust, 500, 500*int64(counts["00"]))
}

func TestAuth_SameCardBurst_VoidMarkWaitReported(t *testing.T) {
	b := sameCardBurst(t)
	marks, connLonger := 0, 0
	for _, tt := range b.taps {
		code := codeOf(tt.step)
		if code != "91" && code != "empty" {
			continue
		}
		if tt.spans == nil {
			t.Errorf("%s: trace not read within %s", tt.step.Name, burstReadBudget)
			continue
		}
		m := markOf(tt.spans)
		t.Logf("%s code=%s void mark: %s", tt.step.Name, code, m)
		if m.found {
			marks++
			if m.acquire > m.stmt {
				connLonger++
			}
		}
		switch {
		case code == "91" && !m.marked:
			t.Errorf("%s answered 91 with no pg MarkVoidPending span", tt.step.Name)
		case code == "empty" && m.marked && !m.cut:
			t.Errorf("%s sent no reply, but its void mark finished uncut", tt.step.Name)
		}
	}
	t.Logf("void marks: %d; waited longer for a connection than for the statement: %d", marks, connLonger)
}

// contended names, per call, the statement that takes the row a same-card burst queues on, and how many statements
// ran after it while the row was held in the B.1 code: policy's ReserveDaily was followed by InsertReservation,
// InsertDecision and the commit, the ledger's ReserveFunds by the hold.placed outbox insert and the commit. B.1 recorded
// no timings (its burst runs at the stream's end), so the baseline is that statement count.
var contended = map[string]struct {
	statement string
	b1After   int
}{
	"Authorize": {"pg ReserveDailyAndDecide", 3},
	"PlaceHold": {"pg ReserveFunds", 2},
}

func TestAuth_SameCardBurst_LockedSectionHalvedAgainstB1(t *testing.T) {
	b := sameCardBurst(t)
	held := map[string][]time.Duration{}
	for _, tt := range b.taps {
		if tt.spans == nil {
			continue
		}
		for _, k := range callsOf(tt.spans, b.baseline) {
			c, ok := contended[k.method]
			if !ok || !k.reached || k.cut {
				continue
			}
			var after []harness.Span
			var row *harness.Span
			for i, p := range k.pgs {
				switch {
				case p.Name == c.statement:
					row, after = &k.pgs[i], nil
				case row != nil && isStatement(p):
					after = append(after, p)
				}
			}
			if row == nil {
				continue // refused before the contended row, so it held nothing
			}
			names := make([]string, len(after))
			for i, s := range after {
				names[i] = s.Name
			}
			// A refused hold ends in a rollback, which frees the row as a commit does.
			ends := slices.Equal(names, []string{"pg commit"}) || slices.Equal(names, []string{"pg rollback"})
			if !ends || 2*len(after) > c.b1After {
				t.Errorf("%s %s: %v ran after %s, want the transaction's end alone (B.1 ran %d)", tt.step.Name, k.method, names, c.statement, c.b1After)
				continue
			}
			held[k.method] = append(held[k.method], after[0].End.Sub(row.End))
		}
	}
	for _, method := range sortedKeys(contended) {
		d := slices.Sorted(slices.Values(held[method]))
		if len(d) == 0 {
			t.Errorf("no %s call of the burst reached %s uncut, so nothing was checked", method, contended[method].statement)
			continue
		}
		t.Logf("  %s: row held after its statement p50 %s max %s (n=%d)", method, ms(d[(len(d)-1)/2]), ms(d[len(d)-1]), len(d))
	}
}

// readTapTrace returns the spans of a 0100's trace once every call card-auth made shows its server side and the trace
// has stopped changing. A tap that was voided stops at its first cut call, which may never have reached the server, so
// its last call alone may lack one; a client span's error cannot tell, as a typed refusal errors it too.
func readTapTrace(t *testing.T, lifecycleID string, voided bool) []harness.Span {
	t.Helper()
	n, since := -1, time.Time{}
	return stack.TraceSpans(t, stack.FindAuthTrace(t, lifecycleID), func(spans []harness.Span) bool {
		if len(spans) != n {
			n, since = len(spans), time.Now()
		}
		root, ok := rootOf(spans)
		if !ok {
			return false
		}
		var clients []harness.Span
		for _, c := range childrenOf(spans, root.ID) {
			if isClient(c) {
				clients = append(clients, c)
			}
		}
		if voided && len(clients) > 0 {
			clients = clients[:len(clients)-1]
		}
		for _, c := range clients {
			if !hasServer(spans, c) {
				return false
			}
		}
		return time.Since(since) >= traceStableFor
	})
}

// baselineOf is each statement's longest duration on the warm taps. A cut span there means the stack is not warm.
func baselineOf(t *testing.T, traces ...[]harness.Span) map[string]time.Duration {
	t.Helper()
	b := map[string]time.Duration{}
	for _, spans := range traces {
		for _, s := range spans {
			if s.Error && !isClient(s) { // the refusal tap's client span errors by design
				t.Fatalf("a baseline tap has a cut span (%s %q after %s): the stack is cold or overloaded, so the burst would measure that", s.Service, s.Name, ms(s.Duration()))
			}
			if isStatement(s) {
				b[s.Service+" "+s.Name] = max(b[s.Service+" "+s.Name], s.Duration())
			}
		}
	}
	for _, k := range sortedKeys(b) {
		t.Logf("baseline %s: %s", k, ms(b[k]))
	}
	return b
}

// call is one gRPC call card-auth made for a tap, with the database time of its server side split up.
type call struct {
	method         string // Authorize, PlaceHold or Release
	client, server harness.Span
	reached        bool           // the server span exists
	pgs            []harness.Span // the server span's pg children, by start
	acquire, stmts time.Duration  // summed pg.acquire and summed statement time
	top            string         // the statement with the largest excess over its baseline
	rowWait        time.Duration  // that excess
	noBaseline     bool           // top never ran on the warm taps, so its whole duration counts as excess
	cut            bool           // a budget cut the call: rowWait is a lower bound
}

func callsOf(spans []harness.Span, baseline map[string]time.Duration) []call {
	root, _ := rootOf(spans)
	var out []call
	for _, c := range childrenOf(spans, root.ID) {
		if !isClient(c) {
			continue
		}
		k := call{method: c.Name[strings.LastIndex(c.Name, "/")+1:], client: c}
		for _, s := range childrenOf(spans, c.ID) {
			if s.Service != "card-auth" {
				k.server, k.reached = s, true
			}
		}
		// A client span errors on a typed refusal too, so only an unanswered call counts its error as a cut.
		k.cut = c.Error
		if k.reached {
			k.cut = k.server.Error
		}
		if k.reached {
			for _, p := range childrenOf(spans, k.server.ID) {
				if p.Name == "pg.acquire" {
					k.pgs, k.acquire, k.cut = append(k.pgs, p), k.acquire+p.Duration(), k.cut || p.Error
					continue
				}
				if !isStatement(p) {
					continue
				}
				k.pgs, k.stmts, k.cut = append(k.pgs, p), k.stmts+p.Duration(), k.cut || p.Error
				b, ok := baseline[p.Service+" "+p.Name]
				if e := harness.Excess(p.Duration(), b); k.top == "" || e > k.rowWait {
					k.top, k.rowWait, k.noBaseline = p.Name, e, !ok
				}
			}
		}
		out = append(out, k)
	}
	return out
}

func tapLine(tt tapTrace, baseline map[string]time.Duration) string {
	head := fmt.Sprintf("%s code=%s", tt.step.Name, codeOf(tt.step))
	if tt.spans == nil {
		return head + " trace not read: out of time"
	}
	root, _ := rootOf(tt.spans)
	line := fmt.Sprintf("%s total=%s root-residual=%s", head, ms(root.Duration()), ms(harness.Residual(root, childrenOf(tt.spans, root.ID))))
	for _, k := range callsOf(tt.spans, baseline) {
		line += fmt.Sprintf(" | %s client=%s", k.method, ms(k.client.Duration()))
		if !k.reached {
			line += " never reached the server"
		} else {
			wait := fmt.Sprintf("%s@%s", ms(k.rowWait), strings.TrimPrefix(k.top, "pg "))
			if k.noBaseline {
				wait += "(no baseline)"
			}
			line += fmt.Sprintf(" server=%s acquire=%s wait=%s stmt=%s", ms(k.server.Duration()), ms(k.acquire), wait, ms(k.stmts-k.rowWait))
		}
		if k.cut {
			line += " cut"
		}
	}
	return line
}

// voidMark is card-auth's void mark for a tap: the connection wait and the MarkVoidPending statement.
type voidMark struct {
	found         bool // a mark ran: a MarkVoidPending span, or a cut acquire with none
	marked        bool // the MarkVoidPending span exists
	acquire, stmt time.Duration
	cut           bool // the mark's 20 ms budget ended one of its spans
}

func (m voidMark) String() string {
	switch {
	case !m.found:
		return "none"
	case !m.marked:
		return fmt.Sprintf("pg.acquire=%s cut, no MarkVoidPending", ms(m.acquire))
	}
	return fmt.Sprintf("pg.acquire=%s MarkVoidPending=%s hit budget=%v", ms(m.acquire), ms(m.stmt), m.cut)
}

// markOf finds the void mark under the tap's root: MarkVoidPending with the acquire before it and the re-read after it,
// or, with no MarkVoidPending, a last acquire that was cut, which is the mark waiting out its budget for a connection.
func markOf(spans []harness.Span) voidMark {
	root, _ := rootOf(spans)
	var m voidMark
	var lastAcquire *harness.Span
	kids := childrenOf(spans, root.ID)
	for i, s := range kids {
		switch s.Name {
		case "pg.acquire":
			lastAcquire = &kids[i]
		case "pg MarkVoidPending":
			m.found, m.marked, m.stmt, m.cut = true, true, s.Duration(), s.Error
			if lastAcquire != nil {
				m.acquire, m.cut = lastAcquire.Duration(), m.cut || lastAcquire.Error
			}
			for _, after := range kids[i+1:] {
				if after.Name == "pg.acquire" || after.Name == "pg GetMessage" {
					m.cut = m.cut || after.Error
				}
			}
			return m
		}
	}
	if lastAcquire != nil && lastAcquire.Error {
		m.found, m.acquire, m.cut = true, lastAcquire.Duration(), true
	}
	return m
}

func rootOf(spans []harness.Span) (harness.Span, bool) {
	for _, s := range spans {
		if s.Service == "card-auth" && s.Name == "card-auth 0100" && s.ParentID == "" {
			return s, true
		}
	}
	return harness.Span{}, false
}

// childrenOf lists the direct children of parentID by start time.
func childrenOf(spans []harness.Span, parentID string) []harness.Span {
	var out []harness.Span
	for _, s := range spans {
		if s.ParentID == parentID && parentID != "" {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b harness.Span) int { return a.Start.Compare(b.Start) })
	return out
}

// isClient reports a gRPC client span of card-auth; otelgrpc names it package.Service/Method.
func isClient(s harness.Span) bool { return s.Service == "card-auth" && strings.Contains(s.Name, "/") }

func isStatement(s harness.Span) bool { return strings.HasPrefix(s.Name, "pg ") }

func hasServer(spans []harness.Span, client harness.Span) bool {
	return slices.ContainsFunc(childrenOf(spans, client.ID), func(s harness.Span) bool { return s.Service != "card-auth" })
}

// largestGap says where most of a server span's unaccounted time sits: before, between or after its pg children.
func largestGap(parent harness.Span, kids []harness.Span) string {
	if len(kids) == 0 {
		return "the whole span: no pg span under it"
	}
	best, where := kids[0].Start.Sub(parent.Start), "before the first pg span ("+kids[0].Name+")"
	for i := 1; i < len(kids); i++ {
		if g := kids[i].Start.Sub(kids[i-1].End); g > best {
			best, where = g, "between "+kids[i-1].Name+" and "+kids[i].Name
		}
	}
	if last := kids[len(kids)-1]; parent.End.Sub(last.End) > best {
		best, where = parent.End.Sub(last.End), "after the last pg span ("+last.Name+")"
	}
	return ms(best) + " " + where
}

// codeOf is the tap's response code, or "empty" when card-auth sent no reply.
func codeOf(st harness.Step) string {
	if st.TimedOut || st.ResponseCode == "" {
		return "empty"
	}
	return st.ResponseCode
}

func ms(d time.Duration) string { return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond)) }

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
