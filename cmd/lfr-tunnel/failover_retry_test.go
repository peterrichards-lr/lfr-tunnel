package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/config"
)

// Failover no longer gives up (#2710), so the pause between rounds is what bounds the load an
// outage puts on the gateways. It must reach the cap and stay there.
func TestNextFailoverBackoffIsCapped(t *testing.T) {
	b := time.Second
	reached := false
	for i := 0; i < 20; i++ {
		b = nextFailoverBackoff(b)
		if b > sameGatewayRetryCap {
			t.Fatalf("round %d: backoff %s is above the cap %s", i, b, sameGatewayRetryCap)
		}
		if b == sameGatewayRetryCap {
			reached = true
		}
	}
	if !reached {
		t.Errorf("backoff never reached the cap %s; ended at %s", sameGatewayRetryCap, b)
	}
}

func TestJitterFailoverBackoffStaysWithinTwentyPercent(t *testing.T) {
	const b = 10 * time.Second
	lo, hi := b-b/5, b+b/5
	varied := false
	for i := 0; i < 1000; i++ {
		got := jitterFailoverBackoff(b)
		if got < lo || got > hi {
			t.Fatalf("jittered %s to %s, outside [%s, %s]", b, got, lo, hi)
		}
		if got != b {
			varied = true
		}
	}
	if !varied {
		t.Error("1000 jittered pauses were all exactly the base value; there is no jitter")
	}
	if got := jitterFailoverBackoff(0); got != 0 {
		t.Errorf("a zero pause must stay zero, got %s", got)
	}
}

// stubRegions points the failover's region fetch at the given gateways and disables cache writes.
func stubRegions(t *testing.T, regions map[string]string) {
	t.Helper()
	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	t.Cleanup(func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave })
	fetchRemoteRegionsFn = func(_ context.Context, c *config.ClientConfig) {
		c.Regions = make(map[string]string, len(regions))
		for k, v := range regions {
			c.Regions[k] = v
		}
	}
	saveRegionCacheFn = func(string, string, bool, []string) {}
}

// A registration that succeeds after the client was told to stop must not be taken: the shutdown
// has already deregistered, so the caller would carry on with a lease nothing will clean up. The
// stop is placed between the gateway's answer and the check after it, which a real round trip can
// only do by racing -- an earlier version of this test cancelled inside the handler, and passed
// with the check deleted because the client usually saw the cancellation first.
func TestReregisterAcrossRegionsDropsASuccessThatArrivesAfterTheStop(t *testing.T) {
	resetCooldowns(t)
	shortenBackoff(t)

	srv := registrationServer(t, http.StatusOK, `{}`, nil) // answers the probe; registration is stubbed
	stubRegions(t, map[string]string{"a": srv.URL})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := registerTunnelFn
	t.Cleanup(func() { registerTunnelFn = orig })
	registerTunnelFn = func(context.Context, string, string, string, string, []client.PortMapping, int, string, map[string]string, string, string, string) (*client.RegisterResponse, error) {
		cancel() // the stop lands after the gateway accepted
		return &client.RegisterResponse{Status: "success", SessionToken: "tok"}, nil
	}

	signOffs := recordSignOffs(t)
	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	if _, ok, refused := reregisterAcrossRegions(ctx, cfg, nil, "sub", nil); ok || refused {
		t.Errorf("a success after the stop must be dropped as ok=false refused=false, got ok=%v refused=%v", ok, refused)
	}
	// Dropped, and signed off: its lease is on the gateway (#2721).
	if got := signOffs(); len(got) != 1 || got[0].token != "tok" {
		t.Errorf("the dropped session was not signed off: %v", got)
	}
}

// A custom domain held by another account is refused identically by every gateway. Retried, it
// would now loop every 30s for as long as the client runs (#2710), so it is final.
func TestReregisterAcrossRegionsStopsOnADomainHeldByAnotherAccount(t *testing.T) {
	for _, msg := range []string{gatewayDomainReservedByAnother, gatewayDomainQuarantined} {
		t.Run(msg, func(t *testing.T) {
			resetCooldowns(t)
			shortenBackoff(t)

			var hits int32
			srv := registrationServer(t, http.StatusConflict, `{"status":"error","error":"`+msg+`"}`, &hits)
			stubRegions(t, map[string]string{"a": srv.URL, "b": srv.URL})

			// Bounded, so a refusal treated as retryable fails here as "not refused" rather than
			// hanging the suite: the loop no longer ends on its own.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t", CustomDomain: "demo.example.com"}
			_, ok, refused := reregisterAcrossRegions(ctx, cfg, nil, "sub", nil)
			if ok || !refused {
				t.Fatalf("expected a refusal, got ok=%v refused=%v", ok, refused)
			}
			if got := atomic.LoadInt32(&hits); got != 1 {
				t.Errorf("expected one attempt, got %d", got)
			}
		})
	}
}

// BOUNDING: a 409 for any other reason -- "Subdomain is already taken" just after a failover is
// usually this client's own lease not yet cleaned up -- is still retried.
func TestReregisterAcrossRegionsRetriesOtherConflicts(t *testing.T) {
	resetCooldowns(t)
	shortenBackoff(t)

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		body := `{"status":"success","session_token":"tok","subdomain_prefix":"sub"}`
		if atomic.AddInt32(&hits, 1) <= 2 {
			w.WriteHeader(http.StatusConflict)
			body = `{"status":"error","error":"Subdomain is already taken"}`
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("writing the response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	stubRegions(t, map[string]string{"a": srv.URL})

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	if _, ok, _ := reregisterAcrossRegions(context.Background(), cfg, nil, "sub", nil); !ok {
		t.Fatalf("a transient 409 must be retried until it clears; gave up after %d attempts", atomic.LoadInt32(&hits))
	}
}

// The client recognises these 409s by their message, so they must match what the server sends,
// read from source.
func TestGatewayDomainRefusalsMatchTheServer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "pkg", "server", "server.go"))
	if err != nil {
		t.Fatalf("reading the server source: %v", err)
	}
	for _, msg := range []string{gatewayDomainReservedByAnother, gatewayDomainQuarantined} {
		want := fmt.Sprintf("Error: %q", msg)
		if !strings.Contains(string(raw), want) {
			t.Errorf("pkg/server/server.go no longer sends %s -- the client would retry that refusal forever", want)
		}
	}
}
