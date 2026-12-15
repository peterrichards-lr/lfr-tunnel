package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"

	chserver "github.com/jpillora/chisel/server"
)

// ordinaryBodies are realistic payloads the WAF's body rules refused when they ran for every
// tunnel (#2688): 8 of the 9 tried on 2026-12-15, the ninth being a markdown "--" that passed.
var ordinaryBodies = []struct{ name, ctype, body string }{
	{"web content: prose 'select ... from'", "application/json", `{"contentFields":[{"contentFieldValue":{"data":"<p>Please select a size from the menu.</p>"}}]}`},
	{"web content: YouTube iframe", "application/json", `{"contentFields":[{"contentFieldValue":{"data":"<iframe src=\"https://www.youtube.com/embed/abc\"></iframe>"}}]}`},
	{"object entry: 'update ... set'", "application/json", `{"description":"Update the price set for Q3"}`},
	{"object entry: inline svg", "application/json", `{"icon":"<svg viewBox=\"0 0 16 16\"><path d=\"M0 0h16v16H0z\"/></svg>"}`},
	{"import: 'Name; ID; Price'", "text/csv", "Name; ID; Price\nWidget; 42; 9.99"},
	{"json: '; ID' in text", "application/json", `{"note":"Batch 7; ID range 100-200"}`},
	{"form: 'delete from'", "application/x-www-form-urlencoded", "comment=Please+delete+from+the+list+anything+older+than+2024"},
	{"form: '; cat' in text", "application/x-www-form-urlencoded", "bio=Dog+person%3B+cat+tolerant"},
}

// wafLeaseHandler is a proxy with the WAF enabled and one lease pointing at a backend that
// records the body it receives.
func wafLeaseHandler(t *testing.T) (*ProxyHandler, *TunnelLease, *string, *bool) {
	t.Helper()
	chiselServer, err := chserver.NewServer(&chserver.Config{Reverse: true})
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(chiselServer)

	got, called := new(string), new(bool)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*called = true
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("backend: reading the proxied body: %v", err)
		}
		*got = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)
	u, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	lease := &TunnelLease{SubdomainPrefix: "waf-optin", FullHost: "waf-optin.lfr-demo.se", LocalPort: port, CreatedAt: time.Now()}
	reg.Lock()
	reg.leases[lease.FullHost] = lease
	reg.Unlock()

	cfg := config.DefaultServerConfig()
	cfg.EnableWAF = true
	return NewProxyHandler(reg, cfg), lease, got, called
}

func post(h *ProxyHandler, ctype, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://waf-optin.lfr-demo.se/o/c/things", strings.NewReader(body))
	r.Host = "waf-optin.lfr-demo.se"
	r.Header.Set("Content-Type", ctype)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// By default (the WAF on, the tunnel not opted in) ordinary content reaches the app untouched.
func TestWAF_BodyNotScannedByDefault(t *testing.T) {
	h, lease, got, called := wafLeaseHandler(t)
	if lease.ScansRequestBodies() {
		t.Fatal("a new lease must not scan request bodies")
	}
	for _, c := range ordinaryBodies {
		*called, *got = false, ""
		rec := post(h, c.ctype, c.body)
		if rec.Code == http.StatusForbidden || !*called {
			t.Errorf("%s: refused (%d) though the tunnel did not opt in to body scanning", c.name, rec.Code)
			continue
		}
		if *got != c.body {
			t.Errorf("%s: the app received %q, want the body unchanged", c.name, *got)
		}
	}
}

// Control: the same payloads ARE refused once the tunnel opts in, so the default above passes
// because the body rules did not run, not because these payloads never matched them.
func TestWAF_BodyScannedWhenTunnelOptsIn(t *testing.T) {
	h, lease, _, called := wafLeaseHandler(t)
	lease.SetScanRequestBodies(true)
	for _, c := range ordinaryBodies {
		*called = false
		if rec := post(h, c.ctype, c.body); rec.Code != http.StatusForbidden || *called {
			t.Errorf("%s: got %d (app called: %v), want 403 with the body rules on", c.name, rec.Code, *called)
		}
	}
}

// The URL, query and header rules still apply to a tunnel that did not opt in.
func TestWAF_NonBodyRulesStillApplyByDefault(t *testing.T) {
	h, _, _, called := wafLeaseHandler(t)
	r := httptest.NewRequest("GET", "http://waf-optin.lfr-demo.se/?file=../../../etc/passwd", nil)
	r.Host = "waf-optin.lfr-demo.se"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || *called {
		t.Fatalf("a traversal in a query parameter got %d (app called: %v), want 403", rec.Code, *called)
	}
}
