package web_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

var (
	linkOrScript = regexp.MustCompile(`<(?:link[^>]*\shref|script[^>]*\ssrc)="([^"]*)"`)
	cssURL       = regexp.MustCompile(`url\(\s*["']?([^"')]*)`)
)

// designPages renders every customer and ops page the dashboard has, by name.
func designPages(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	g := newRig(t)
	withSubaccounts(g)
	g.fake.subDetail["a1"] = agentSubaccount
	for _, p := range []string{"/login", "/signup", "/account", "/sub-accounts", "/sub-accounts/a1", "/sub-accounts/new", "/transactions", "/api-clients", "/no-such-page"} {
		rec := g.get(p)
		want := http.StatusOK
		if p == "/no-such-page" {
			want = http.StatusNotFound
		}
		if rec.Code != want {
			t.Fatalf("%s: %d, want %d", p, rec.Code, want)
		}
		out[p] = rec.Body.String()
	}
	o := newOpsRig(t, "", "")
	paid, _ := settledPayment(t)
	for p, rig := range map[string]*opsRig{"/ops/days": o, "/ops/money": o, "/ops/exceptions": o, "/ops/timeline": o, "/ops/timeline/lc-paid": paid} {
		rec := rig.do("GET", p, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", p, rec.Code)
		}
		out[p] = rec.Body.String()
	}
	return out
}

func TestDesign_PagesLoadOnlySelfHostedStylesAndFonts(t *testing.T) {
	for path, body := range designPages(t) {
		refs := linkOrScript.FindAllStringSubmatch(body, -1)
		if len(refs) == 0 {
			t.Errorf("%s links no stylesheet or script: %s", path, body)
		}
		for _, m := range refs {
			if !strings.HasPrefix(m[1], "/static/") {
				t.Errorf("%s loads %q, which is not under /static/", path, m[1])
			}
		}
		for _, bad := range []string{`style="`, "fonts.googleapis", "fonts.gstatic", "@import"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s contains %q", path, bad)
			}
		}
	}
}

func TestDesign_StylesheetsReferenceOnlyBundledFonts(t *testing.T) {
	g := newRig(t)
	for _, sheet := range []string{"/static/tokens.css", "/static/style.css"} {
		rec := g.get(sheet)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", sheet, rec.Code)
		}
		css := rec.Body.String()
		if strings.Contains(css, "@import") || strings.Contains(css, "url(http") {
			t.Errorf("%s imports or loads from another origin", sheet)
		}
		for _, m := range cssURL.FindAllStringSubmatch(css, -1) {
			if !strings.HasPrefix(m[1], "fonts/") {
				t.Errorf("%s has url(%s), want only fonts/", sheet, m[1])
			}
		}
	}
	for _, font := range []string{"/static/fonts/InterVariable.woff2", "/static/fonts/JetBrainsMonoVariable.woff2"} {
		if rec := g.get(font); rec.Code != http.StatusOK {
			t.Errorf("%s: %d", font, rec.Code)
		}
	}
}

func TestLayout_BandHasNoIconChip(t *testing.T) {
	pages := designPages(t)
	for _, p := range []string{"/account", "/transactions", "/ops/days"} {
		if !strings.Contains(pages[p], `class="band"`) {
			t.Errorf("%s has no panel header", p)
		}
		if strings.Contains(pages[p], "chip-icon") {
			t.Errorf("%s has an icon chip beside a panel title", p)
		}
	}
}

func TestAddFunds_HasAGhostMoveMoneyLink(t *testing.T) {
	body := newRig(t).get("/account").Body.String()
	i := strings.Index(body, `<form id="add-funds-form"`)
	if i < 0 {
		t.Fatal("no Add funds form")
	}
	form := body[i : i+strings.Index(body[i:], "</form>")]
	mustContain(t, form, `<a id="move-money-link" class="btn btn-quiet" href="/sub-accounts">Move money</a>`)
	if n := strings.Count(body, `id="move-money-link"`); n != 1 {
		t.Errorf("%d Move money links, want 1", n)
	}
	if n := len(regexp.MustCompile(`<button[^>]*>Add funds</button>`).FindAllString(body, -1)); n != 1 {
		t.Errorf("%d Add funds buttons, want exactly 1", n)
	}
}
