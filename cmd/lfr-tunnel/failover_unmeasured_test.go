package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"
)

// #2677: a failover whose latency probe heard nothing registered with whichever gateway Go's map
// iteration produced first, and logged it as region ''. Seen in production: a client in Europe on a
// degraded network landed on apac at 1.7s per round trip.

// unprobeableGateway answers the health probe as a gateway that cannot carry a session, but accepts
// a registration -- the shape of the production case, where every probe timed out and the
// registration that followed succeeded anyway.
func unprobeableGateway(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","session_token":"tok","subdomain_prefix":"sub"}`)) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv
}

// failoverWithNoAnswers runs reregisterAcrossRegions against gateways none of which answer the
// probe, starting from the given discovery host, and returns the region it registered on.
func failoverWithNoAnswers(t *testing.T, regions map[string]string, discovery string, ranking []string) *config.ClientConfig {
	t.Helper()
	resetCooldowns(t)
	shortenBackoff(t)
	oldRanking := lastProbeRanking.get()
	lastProbeRanking.mu.Lock()
	lastProbeRanking.names = ranking
	lastProbeRanking.mu.Unlock()
	t.Cleanup(func() {
		lastProbeRanking.mu.Lock()
		lastProbeRanking.names = oldRanking
		lastProbeRanking.mu.Unlock()
	})
	oldSlow := slowRegionProbeTimeout
	slowRegionProbeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { slowRegionProbeTimeout = oldSlow })

	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	t.Cleanup(func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave })
	fetchRemoteRegionsFn = func(_ context.Context, c *config.ClientConfig) {
		c.Regions = make(map[string]string, len(regions))
		for k, v := range regions {
			c.Regions[k] = v
		}
	}
	saveRegionCacheFn = func(string, string, bool, []string) {}

	cfg := &config.ClientConfig{ServerURL: discovery, AuthToken: "t"}
	if _, ok, _ := reregisterAcrossRegions(context.Background(), cfg, nil, "sub", nil); !ok {
		t.Fatal("the failover did not register anywhere; every gateway here accepts a registration")
	}
	return cfg
}

func TestFailoverWithNoProbeAnswerUsesTheLastMeasurement(t *testing.T) {
	apac, in, sa := unprobeableGateway(t), unprobeableGateway(t), unprobeableGateway(t)
	regions := map[string]string{"apac": apac.URL, "in": in.URL, "sa": sa.URL}

	// Repeated, starting from a different discovery host each time: map order varies between runs,
	// so a single pass could succeed by luck.
	for i := 0; i < 12; i++ {
		discovery := []string{apac.URL, in.URL, sa.URL}[i%3]
		cfg := failoverWithNoAnswers(t, regions, discovery, []string{"eu", "sa", "in", "apac"})
		if cfg.Region != "sa" || cfg.ServerURL != sa.URL {
			t.Fatalf("run %d: registered on %q (%s); want 'sa', the fastest still available in the last measurement",
				i, cfg.Region, cfg.ServerURL)
		}
	}
}

func TestFailoverWithNoProbeAnswerAndNoMeasurementUsesTheDiscoveryHost(t *testing.T) {
	apac, in, sa := unprobeableGateway(t), unprobeableGateway(t), unprobeableGateway(t)
	regions := map[string]string{"sa": sa.URL, "in": in.URL, "apac": apac.URL}
	names := map[string]string{sa.URL: "sa", in.URL: "in", apac.URL: "apac"}

	for i := 0; i < 12; i++ {
		discovery := []string{sa.URL, in.URL, apac.URL}[i%3]
		cfg := failoverWithNoAnswers(t, regions, discovery, nil)
		if cfg.ServerURL != discovery || cfg.Region != names[discovery] {
			t.Fatalf("run %d: registered on %q (%s); want the discovery host %s, named %q",
				i, cfg.Region, cfg.ServerURL, discovery, names[discovery])
		}
	}
}

// The shape the edge E2E caught: the discovery host -- a working gateway that just served the
// region list -- is not in that list, and the list names only a host that cannot be reached.
// Preferring the list left a drained client with nowhere to go; the host that answered must win.
func TestFailoverWithNoProbeAnswerPrefersTheHostThatServedTheList(t *testing.T) {
	working := unprobeableGateway(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	cfg := failoverWithNoAnswers(t, map[string]string{"eu": deadURL, "central": deadURL}, working.URL, nil)
	if cfg.ServerURL != working.URL {
		t.Fatalf("registered on %s; want the discovery host %s that served the region list", cfg.ServerURL, working.URL)
	}
	if cfg.Region != "" {
		t.Errorf("region %q: the discovery host is not an advertised region, so no region name applies", cfg.Region)
	}
}

// CONTROL for the two above: a region that DOES answer the probe is still elected on its latency,
// whatever the ranking says. Without this, a fallback that ignored the probe entirely would pass.
func TestFailoverStillElectsARegionThatAnswers(t *testing.T) {
	apac, sa := unprobeableGateway(t), unprobeableGateway(t)
	good := registrationServer(t, http.StatusOK, `{"status":"success","session_token":"tok","subdomain_prefix":"sub"}`, nil)
	regions := map[string]string{"apac": apac.URL, "good": good.URL, "sa": sa.URL}

	cfg := failoverWithNoAnswers(t, regions, apac.URL, []string{"sa", "apac"})
	if cfg.Region != "good" {
		t.Errorf("registered on %q; want 'good', the only region that answered the probe", cfg.Region)
	}
}

func TestRegionDiscoveryURLIsDeterministic(t *testing.T) {
	cfg := &config.ClientConfig{Regions: map[string]string{
		"eu": "https://tunnel.example", "central": "https://tunnel.example",
		"us": "https://us.example", "sa": "https://sa.example", "apac": "https://apac.example", "in": "https://in.example",
	}}
	for i := 0; i < 50; i++ {
		if got := regionDiscoveryURL(cfg, nil, "https://tunnel.example"); got != "https://apac.example" {
			t.Fatalf("run %d: regionDiscoveryURL = %q; want the same host every time (first by name)", i, got)
		}
	}
}

func TestUnmeasuredFallback(t *testing.T) {
	regions := map[string]string{"apac": "https://apac.example", "sa": "https://sa.example", "edge-sa": "https://sa.example"}
	for _, tc := range []struct {
		name               string
		ranking            []string
		discovery          string
		wantName, wantHost string
	}{
		{"ranking first, skipping a region no longer offered", []string{"eu", "sa", "apac"}, "https://apac.example", "sa", "https://sa.example"},
		{"no ranking: the discovery host, named by its shortest alias", nil, "https://sa.example", "sa", "https://sa.example"},
		{"no ranking: a discovery host outside the list keeps no name", nil, "https://us.example", "", "https://us.example"},
		{"no ranking, no discovery: first by name, aliases collapsed", nil, "", "apac", "https://apac.example"},
		{"ranking names nothing on offer: falls through to discovery", []string{"eu", "us"}, "https://sa.example", "sa", "https://sa.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, host, why := unmeasuredFallback(regions, tc.ranking, tc.discovery)
			if name != tc.wantName || host != tc.wantHost || why == "" {
				t.Errorf("unmeasuredFallback = (%q, %q, %q); want (%q, %q) with a reason", name, host, why, tc.wantName, tc.wantHost)
			}
		})
	}
	if _, host, _ := unmeasuredFallback(map[string]string{}, nil, ""); host != "" {
		t.Errorf("nothing to choose from: got %q, want \"\"", host)
	}
}
