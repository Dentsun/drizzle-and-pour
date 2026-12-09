package web_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestNotFound_SignedOut_IsAStyledPageThatLinksToLogIn(t *testing.T) {
	g := newRig(t)
	rec := g.do("GET", "/no/such/page", nil, "")
	body := rec.Body.String()
	if rec.Code != http.StatusNotFound || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("got %d %q, want 404 and HTML", rec.Code, rec.Header().Get("Content-Type"))
	}
	mustContain(t, body, "<html", `<a class="wordmark" href="/login">Drizzle</a>`, `<h1 class="t-title">Page not found</h1>`,
		`<a class="btn btn-accent" href="/login">Log in</a>`, `href="/static/style.css"`)
	if strings.Contains(body, `href="/account"`) || strings.Contains(body, "404 page not found") {
		t.Errorf("a signed-out visitor is sent to log in, with no plain 404 text:\n%s", body)
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers %v, want the page security headers", rec.Header())
	}
}

func TestNotFound_SignedIn_LinksBackToAccountWithoutAskingTheAPI(t *testing.T) {
	g := newRig(t)
	rec := g.get("/agents")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", rec.Code)
	}
	mustContain(t, rec.Body.String(), `<a class="btn btn-accent" href="/account">Back to Account</a>`)
	if len(g.fake.calls) != 0 {
		t.Errorf("a missing page made calls %v; the cookie alone picks the link", g.fake.calls)
	}
}

func TestNotFound_EveryMethodGetsIt_AndRealRoutesAreUntouched(t *testing.T) {
	g := newRig(t)
	if rec := g.do("POST", "/nowhere", url.Values{}, ""); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Page not found") {
		t.Errorf("POST /nowhere = %d, want the 404 page", rec.Code)
	}
	if rec := g.do("GET", "/", nil, g.fake.bearer); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/account" {
		t.Errorf("GET / = %d to %q, want 303 to /account", rec.Code, rec.Header().Get("Location"))
	}
	if rec := g.do("GET", "/healthz", nil, ""); rec.Code != http.StatusOK {
		t.Errorf("GET /healthz = %d, want 200", rec.Code)
	}
	if rec := g.do("GET", "/login", nil, ""); rec.Code != http.StatusOK {
		t.Errorf("GET /login = %d, want 200", rec.Code)
	}
}
