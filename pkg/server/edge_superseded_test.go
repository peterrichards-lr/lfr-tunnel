package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"
)

func recordCleanups(r *Registry) func() map[string]LeaseStillServed {
	var mu sync.Mutex
	got := map[string]LeaseStillServed{}
	r.OnLeaseCleanup = func(lease *TunnelLease, still LeaseStillServed) {
		mu.Lock()
		got[lease.FullHost] = still
		mu.Unlock()
	}
	return func() map[string]LeaseStillServed {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = map[string]LeaseStillServed{}
		return out
	}
}

func threePorts() []PortMapping {
	return []PortMapping{{LocalPort: 8080}, {LocalPort: 8081}, {LocalPort: 8082}}
}

// The production sequence (#2729): re-register on the same gateway, then the sweep cleans the
// OLD session up. Everything of it is still served by the new session, so nothing may be
// released on its behalf. Cleaning up the live session afterwards releases everything.
func TestCleaningUpASupersededSessionReleasesNothingStillServed(t *testing.T) {
	r := newTestRegistry(t)
	cleaned := recordCleanups(r)
	domains := []string{"lfr-demo.se"}

	old, _, err := r.Register("u1", "peters", threePorts(), domains, 0, "", "", nil)
	if err != nil {
		t.Fatalf("first register: %v", err)
	}
	live, _, err := r.Register("u1", "peters", threePorts(), domains, 0, "", "", nil)
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}

	r.CleanLease(old)
	got := cleaned()
	if len(got) != 3 {
		t.Fatalf("expected the old session's 3 leases cleaned up, got %v", got)
	}
	for host, still := range got {
		if !still.Host || !still.Subdomain {
			t.Errorf("old session's lease for %s released %+v while the new session serves it -- central would drop the live tunnel (#2729)", host, still)
		}
	}

	r.CleanLease(live)
	for host, still := range cleaned() {
		if still.Host || still.Subdomain {
			t.Errorf("the last session's lease for %s was held back %+v -- it would never be released", host, still)
		}
	}
}

// Review of #2730: the LIVE session cleaned up first (a stop, a kick) while the superseded one is
// still listed awaiting the sweep. The live one owns every routing entry, so its release must
// happen now -- judging by the sessions listed made it wait on the sweep, indefinitely if the
// old session's port had been handed to another tunnel.
func TestTheLiveSessionsOwnCleanupReleasesAtOnce(t *testing.T) {
	r := newTestRegistry(t)
	cleaned := recordCleanups(r)
	domains := []string{"lfr-demo.se"}

	if _, _, err := r.Register("u1", "peters", threePorts(), domains, 0, "", "", nil); err != nil {
		t.Fatal(err)
	}
	live, _, err := r.Register("u1", "peters", threePorts(), domains, 0, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	r.CleanLease(live)
	got := cleaned()
	if len(got) != 3 {
		t.Fatalf("expected the live session's 3 leases cleaned up, got %v", got)
	}
	for host, still := range got {
		if still.Host || still.Subdomain {
			t.Errorf("stopping the live session held %s back %+v because a superseded session was still listed", host, still)
		}
	}
}

// Review of #2730: a re-register with FEWER ports. The old session's extra hosts are not served
// by anyone any more, so their DNS name and rate limiter must be released; the subdomain as a
// whole is still served, so central must not be told it is gone.
func TestAReRegisterWithFewerPortsReleasesTheHostsItDropped(t *testing.T) {
	r := newTestRegistry(t)
	cleaned := recordCleanups(r)
	domains := []string{"lfr-demo.se"}

	old, _, err := r.Register("u1", "peters", threePorts(), domains, 0, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Register("u1", "peters", []PortMapping{{LocalPort: 8080}}, domains, 0, "", "", nil); err != nil {
		t.Fatal(err)
	}

	r.CleanLease(old)
	got := cleaned()
	want := map[string]LeaseStillServed{
		"peters.lfr-demo.se":      {Host: true, Subdomain: true},
		"peters-8081.lfr-demo.se": {Host: false, Subdomain: true},
		"peters-8082.lfr-demo.se": {Host: false, Subdomain: true},
	}
	for host, w := range want {
		if g, ok := got[host]; !ok || g != w {
			t.Errorf("%s: got %+v (cleaned=%v), want %+v", host, g, ok, w)
		}
	}
}

// Subdomain-less leases (a single custom domain each) share an empty prefix. Two different
// custom domains of one user must not be mistaken for a re-registration of each other.
func TestCleanLeaseDoesNotConfuseTwoCustomDomains(t *testing.T) {
	r := newTestRegistry(t)
	cleaned := recordCleanups(r)
	ports := []PortMapping{{LocalPort: 8080}}

	first, _, err := r.Register("u1", "", ports, []string{"shop.example.com"}, 0, "", "", nil)
	if err != nil {
		t.Fatalf("register first custom domain: %v", err)
	}
	if _, _, err := r.Register("u1", "", ports, []string{"docs.example.com"}, 0, "", "", nil); err != nil {
		t.Fatalf("register second custom domain: %v", err)
	}

	r.CleanLease(first)
	for host, still := range cleaned() {
		if still.Host || still.Subdomain {
			t.Errorf("%s was held back %+v by an unrelated custom domain; it would never be released", host, still)
		}
	}
}

// End to end on an edge: the cleanup of a superseded session must not reach central, and the
// cleanup of the last session still must (#2729). This is the production sequence of
// 2026-12-16: register, re-register on the same edge, sweep the old session.
func TestEdgeDoesNotDeregisterASubdomainItStillServes(t *testing.T) {
	var mu sync.Mutex
	deregisters := 0
	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Edge-Token") != "edge-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/internal/edge-register":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"user_id":"u1","subdomain_prefix":"peters","rate_limit":50}`)); err != nil {
				t.Errorf("mock control plane: %v", err)
			}
		case "/api/internal/edge-deregister":
			mu.Lock()
			deregisters++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer controlPlane.Close()

	edge, err := NewServer(&config.ServerConfig{
		Domains:         []string{"lfr-demo.online"},
		BindAddr:        ":0",
		ChiselBindAddr:  ":0",
		ControlPlaneURL: controlPlane.URL,
		EdgeToken:       "edge-secret",
	})
	if err != nil {
		t.Fatalf("edge server: %v", err)
	}
	front := httptest.NewServer(edge)
	defer front.Close()

	register := func() string {
		t.Helper()
		body := []byte(`{"subdomain_prefix":"peters","auth_token":"pat","ports":[{"local_port":8080}]}`)
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Post(front.URL+"/api/register", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		defer func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("closing register response: %v", err)
			}
		}()
		var rr RegisterResponse
		if err := json.NewDecoder(resp.Body).Decode(&rr); err != nil || rr.SessionToken == "" {
			t.Fatalf("register: status %d, decode err %v, token %q", resp.StatusCode, err, rr.SessionToken)
		}
		return rr.SessionToken
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return deregisters
	}

	old := register()
	live := register()

	edge.registry.CleanLease(old)  // the sweep finding the old session gone
	edge.registry.CleanLease(live) // the tunnel really ending

	deadline := time.Now().Add(3 * time.Second)
	for count() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// Give a wrongly sent second notification (they are asynchronous) time to land.
	time.Sleep(200 * time.Millisecond)

	if got := count(); got != 1 {
		t.Fatalf("central received %d deregistrations, want exactly 1 (for the last session): "+
			"cleaning up a session the client had already replaced on this edge told central the "+
			"subdomain was gone, and central dropped the live tunnel (#2729)", got)
	}
}
