package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

// serverWithASite is a gateway serving one tunnelled site, site.example.com, whose machine
// answers every request 200. rateLimit is the tunnel's per-tunnel limit (0 = none).
func serverWithASite(t *testing.T, rateLimit int) *Server {
	t.Helper()
	srv, _, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
	srv.registry.Lock()
	srv.registry.leases["site.example.com"] = &TunnelLease{
		SubdomainPrefix: "site", FullHost: "site.example.com", LocalPort: port,
		RateLimit: rateLimit, CreatedAt: time.Now(),
	}
	srv.registry.Unlock()
	return srv
}

// burstOf sends n requests for target at once, all from one visitor, and counts the answers.
func burstOf(srv *Server, target string, n int) (codes map[int]int, retryAfter string) {
	codes = map[int]int{}
	for i := 0; i < n; i++ {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.RemoteAddr = "198.51.100.7:40000"
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		codes[w.Code]++
		if w.Code == http.StatusTooManyRequests && retryAfter == "" {
			retryAfter = w.Header().Get("Retry-After")
		}
	}
	return codes, retryAfter
}

// #2732: the gateway's per-address API limit (10 a second, then an auto-ban) ran before the host
// was known, so a tunnelled site's own /api/ paths -- Liferay's /api/jsonws, an app's REST API --
// were refused 429 for a visitor using them at an ordinary pace, and could get the visitor banned.
func TestATunnelledSitesAPIIsNotHeldToTheGatewaysAPILimit(t *testing.T) {
	srv := serverWithASite(t, 0)

	codes, _ := burstOf(srv, "http://site.example.com/api/jsonws/invoke", 100)

	if codes[http.StatusOK] != 100 {
		t.Errorf("100 requests to the site's own /api/ got %v, want all 200: the gateway's API limit is refusing the site's traffic", codes)
	}
	if srv.isBlacklisted("198.51.100.7") {
		t.Error("a visitor of the tunnelled site was auto-banned for using its API")
	}
}

// BOUNDING: the gateway's own API is still limited per address.
func TestTheGatewaysOwnAPIIsStillLimited(t *testing.T) {
	srv := serverWithASite(t, 0)

	codes, retryAfter := burstOf(srv, "http://tunnel.example.com/api/version", 40)

	if codes[http.StatusTooManyRequests] == 0 {
		t.Fatalf("40 requests at once to the gateway's own API got %v; its per-address limit no longer applies", codes)
	}
	if retryAfter != "1" {
		t.Errorf("the gateway's 429 carries Retry-After %q, want \"1\"", retryAfter)
	}
}

// #2732: a tunnel's burst was two seconds of its rate. A DXP page fetches up to a couple of hundred
// files on a cold load, so at the fleet's 100 a second two cold page loads together ran it dry.
func TestATunnelsBurstHoldsSeveralColdPageLoads(t *testing.T) {
	srv := serverWithASite(t, 100)

	codes, _ := burstOf(srv, "http://site.example.com/o/frontend-js-web/liferay/global.bundle.js", 600)

	if codes[http.StatusOK] != 600 {
		t.Errorf("600 requests at once (three cold DXP page loads) at a 100/s limit got %v, want all 200", codes)
	}
}

// BOUNDING: the burst is bigger, not unlimited, and the tunnel's 429 says when to retry.
func TestATunnelsSustainedRateIsStillLimited(t *testing.T) {
	srv := serverWithASite(t, 10)

	start := time.Now()
	codes, retryAfter := burstOf(srv, "http://site.example.com/page", 150)
	// The bucket refills at 10/s while the requests run, so a slow runner may fairly let a
	// few more through; anything past that is the burst not being applied.
	refilled := int(time.Since(start).Seconds()*10) + 1

	allowed := codes[http.StatusOK]
	burst := 10 * tunnelBurstSeconds
	if allowed < burst || allowed > burst+refilled {
		t.Errorf("150 requests at once at a 10/s limit let %d through, want the burst of %d (+%d refilled while they ran)", allowed, burst, refilled)
	}
	if codes[http.StatusTooManyRequests] == 0 {
		t.Fatalf("got %v: past the burst, the tunnel's rate limit refused nothing", codes)
	}
	if retryAfter != "1" {
		t.Errorf("the tunnel's 429 carries Retry-After %q, want \"1\"", retryAfter)
	}
}
