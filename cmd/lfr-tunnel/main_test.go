package main

import (
	"context"
	"errors"
	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/config"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPIDManagement(t *testing.T) {
	sub := "test-subdomain"

	err := writePID(sub, 12345)
	if err != nil {
		t.Fatalf("Failed to write PID: %v", err)
	}

	pid, err := readPID(sub)
	if err != nil {
		t.Fatalf("Failed to read PID: %v", err)
	}
	if pid != 12345 {
		t.Errorf("Expected PID 12345, got %d", pid)
	}

	subs, err := getActiveSubdomains()
	if err != nil {
		t.Fatalf("Failed to get active subdomains: %v", err)
	}
	found := false
	for _, s := range subs {
		if s == sub {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Expected to find subdomain %s", sub)
	}

	// Clean up
	path, _err := getPIDFilePath(sub)
	_ = _err            //nolint:errcheck
	_ = os.Remove(path) //nolint:errcheck
}

func TestIsPIDRunning(t *testing.T) {
	// Current process is definitely running
	if !isPIDRunning(os.Getpid()) {
		t.Errorf("Current PID should be running")
	}

	// Large unlikely PID
	if isPIDRunning(9999999) {
		t.Errorf("Unlikely PID should not be running")
	}
}

func TestArrayFlags(t *testing.T) {
	var a arrayFlags
	_ = a.Set("foo") //nolint:errcheck
	_ = a.Set("bar") //nolint:errcheck
	if a.String() != "foo, bar" {
		t.Errorf("Expected 'foo, bar', got %s", a.String())
	}
}

func TestProbeFastestRegion(t *testing.T) {
	regions := map[string]string{
		"local": "http://127.0.0.1:0", // won't connect, will fail
	}
	// It will return an empty string or whatever is fastest (none in this case, meaning default/error)
	// We just want to ensure it doesn't panic
	_, _ = probeFastestRegion(context.Background(), regions) //nolint:errcheck
}

// newHealthyEdge returns a stand-in edge node that answers probeFastestRegion's
// health check, so region election is decided locally rather than by whichever
// real edges happen to be powered up.
func newHealthyEdge(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestResolveServerURL_OfflineRegionFallback(t *testing.T) {
	usSrv := newHealthyEdge(t)
	euSrv := newHealthyEdge(t)

	// resolveServerURL otherwise reaches production: fetchRemoteRegions replaces
	// cfg.Regions with the live region list (which would put 'apac' back and defeat
	// the fixture), and saveRegionCache writes to the real ~/.lfr-tunnel. Stub both.
	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	defer func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave }()
	fetchRemoteRegionsFn = func(context.Context, *config.ClientConfig) {}
	var cachedRegion, cachedURL string
	saveRegionCacheFn = func(bestRegion, serverURL string, _ bool, _ []string) {
		cachedRegion, cachedURL = bestRegion, serverURL
	}

	cfg := &config.ClientConfig{
		Region:    "apac",
		ServerURL: "https://tunnel.invalid",
		Regions: map[string]string{
			"us": usSrv.URL,
			"eu": euSrv.URL,
		},
	}

	resolveServerURL(context.Background(), cfg, false)

	// 'apac' is absent from Regions, standing in for an offline edge, so resolution
	// must fall back to one of the two reachable regions.
	if cfg.Region == "apac" {
		t.Fatalf("Expected region failover from offline 'apac', but cfg.Region was still 'apac'")
	}
	if cfg.Region != "us" && cfg.Region != "eu" {
		t.Fatalf("Expected failover to 'us' or 'eu', got %q", cfg.Region)
	}
	if want := cfg.Regions[cfg.Region]; cfg.ServerURL != want {
		t.Errorf("Expected ServerURL %q for elected region %q, got %q", want, cfg.Region, cfg.ServerURL)
	}
	// The elected region must also be the one persisted, or the next client start
	// reads back a region that disagrees with the one actually in use.
	if cachedRegion != cfg.Region || cachedURL != cfg.ServerURL {
		t.Errorf("Expected region cache to record %q/%q, got %q/%q",
			cfg.Region, cfg.ServerURL, cachedRegion, cachedURL)
	}
}

// registrationServer stands in for a gateway. It answers /api/healthz with 200 so
// probeFastestRegion will elect it, and returns the given status and body for
// /api/register, counting the registration attempts it receives.
func registrationServer(t *testing.T, status int, body string, hits *int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if hits != nil {
			atomic.AddInt32(hits, 1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body)) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv
}

// shortenBackoff removes the real retry pauses so failover tests stay fast.
func shortenBackoff(t *testing.T) {
	t.Helper()
	orig := failoverRetryBackoff
	failoverRetryBackoff = time.Millisecond
	t.Cleanup(func() { failoverRetryBackoff = orig })
}

// resetCooldowns clears failover cooldown state so tests don't leak into each other
// through the package-level tracker.
func resetCooldowns(t *testing.T) {
	t.Helper()
	cooldowns.mu.Lock()
	cooldowns.until = make(map[string]time.Time)
	cooldowns.mu.Unlock()
	t.Cleanup(func() {
		cooldowns.mu.Lock()
		cooldowns.until = make(map[string]time.Time)
		cooldowns.mu.Unlock()
	})
}

// TestRegionCooldownSurvivesRemoteRefresh is the regression test for #1121: a region
// put into cooldown must stay excluded even though resolveServerURL refreshes
// cfg.Regions from the gateway, which previously restored the entry and let the client
// re-elect the region it had just failed away from.
func TestRegionCooldownSurvivesRemoteRefresh(t *testing.T) {
	resetCooldowns(t)
	failedSrv := newHealthyEdge(t)
	goodSrv := newHealthyEdge(t)

	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	defer func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave }()
	// Stand in for the live gateway: always re-advertises both regions, including the
	// failed one. This is exactly the behaviour that defeated the old delete().
	fetchRemoteRegionsFn = func(_ context.Context, c *config.ClientConfig) {
		c.Regions = map[string]string{"apac": failedSrv.URL, "eu": goodSrv.URL}
	}
	saveRegionCacheFn = func(string, string, bool, []string) {}

	cooldowns.exclude(failedSrv.URL, regionFailoverCooldown)

	cfg := &config.ClientConfig{Region: "", ServerURL: failedSrv.URL}
	resolveServerURL(context.Background(), cfg, false)

	if cfg.Region == "apac" {
		t.Fatalf("region in cooldown was re-elected; cooldown did not survive the region refresh")
	}
	if cfg.Region != "eu" {
		t.Fatalf("expected election of 'eu', got %q", cfg.Region)
	}
	if cfg.ServerURL != goodSrv.URL {
		t.Errorf("expected ServerURL %q, got %q", goodSrv.URL, cfg.ServerURL)
	}
}

// TestRegionCooldownFallsBackWhenAllExcluded checks that excluding every region does
// not leave the client with nowhere to go -- retrying a recently-failed region beats
// having no gateway at all.
func TestRegionCooldownFallsBackWhenAllExcluded(t *testing.T) {
	resetCooldowns(t)
	onlySrv := newHealthyEdge(t)

	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	defer func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave }()
	fetchRemoteRegionsFn = func(_ context.Context, c *config.ClientConfig) {
		c.Regions = map[string]string{"eu": onlySrv.URL}
	}
	saveRegionCacheFn = func(string, string, bool, []string) {}

	cooldowns.exclude(onlySrv.URL, regionFailoverCooldown)

	cfg := &config.ClientConfig{Region: "", ServerURL: onlySrv.URL}
	resolveServerURL(context.Background(), cfg, false)

	if cfg.Region != "eu" {
		t.Fatalf("expected fallback to the only region even though it is in cooldown, got %q", cfg.Region)
	}
}

// TestRegionCooldownExpires confirms a cooldown is not permanent.
func TestRegionCooldownExpires(t *testing.T) {
	resetCooldowns(t)
	regions := map[string]string{"apac": "https://apac.invalid", "eu": "https://eu.invalid"}

	cooldowns.exclude("https://apac.invalid", 1*time.Millisecond)
	if got := cooldowns.filter(regions); len(got) != 1 {
		t.Fatalf("expected 'apac' filtered out while in cooldown, got %v", got)
	}

	time.Sleep(5 * time.Millisecond)
	if got := cooldowns.filter(regions); len(got) != 2 {
		t.Errorf("expected cooldown to expire and both regions to return, got %v", got)
	}
}

// TestRegionCooldownClear covers the successful-reconnect path clearing prior state.
func TestRegionCooldownClear(t *testing.T) {
	resetCooldowns(t)
	regions := map[string]string{"apac": "https://apac.invalid", "eu": "https://eu.invalid"}

	cooldowns.exclude("https://APAC.invalid", regionFailoverCooldown)
	if _, present := cooldowns.filter(regions)["apac"]; present {
		t.Fatalf("exclude should be case-insensitive on the host")
	}

	cooldowns.clear("https://apac.invalid")
	if _, present := cooldowns.filter(regions)["apac"]; !present {
		t.Errorf("clear should return the region to the candidate set")
	}
}

// TestRegionDiscoveryURLAvoidsFailedRegion covers #1121's second half: the region list
// must not be refetched from the edge we are trying to exclude.
func TestRegionDiscoveryURLAvoidsFailedRegion(t *testing.T) {
	cfg := &config.ClientConfig{
		Regions: map[string]string{
			"apac":    "https://apac.example",
			"central": "https://central.example",
		},
	}

	if got := regionDiscoveryURL(cfg, nil, "https://apac.example"); got != "https://central.example" {
		t.Errorf("expected the central control plane to be preferred, got %q", got)
	}

	// With central itself the failed region, any other region will do.
	cfg2 := &config.ClientConfig{Regions: map[string]string{"central": "https://central.example"}}
	if got := regionDiscoveryURL(cfg2, nil, "https://central.example"); got != "" {
		t.Errorf("expected no discovery URL when only the failed region is known, got %q", got)
	}

	// Falls back to the primary map when cfg has been emptied.
	cfg3 := &config.ClientConfig{}
	primary := map[string]string{"eu": "https://eu.example"}
	if got := regionDiscoveryURL(cfg3, primary, "https://apac.example"); got != "https://eu.example" {
		t.Errorf("expected fallback to the primary region map, got %q", got)
	}
}

// TestExcludeFailedRegionSkipsAfterFailback is the regression test for #1137. A failback
// that fails restores the region the client was already serving from and logs that it is
// staying there -- but execution then fell into the failover path, which cooled that
// region down as though it were the casualty, abandoning a healthy edge.
func TestExcludeFailedRegionSkipsAfterFailback(t *testing.T) {
	resetCooldowns(t)

	newCfg := func() *config.ClientConfig {
		return &config.ClientConfig{
			Region:    "eu",
			ServerURL: "https://eu.example",
			Regions: map[string]string{
				"eu":      "https://eu.example",
				"central": "https://central.example",
			},
		}
	}

	// After a failed failback: no cooldown, and discovery stays where it is.
	cfg := newCfg()
	excludeFailedRegion(cfg, nil, "https://eu.example", true, false)
	if _, present := cooldowns.filter(cfg.Regions)["eu"]; !present {
		t.Error("the region returned to after a failed failback must stay a candidate; cooling it down abandons a healthy edge")
	}
	if cfg.ServerURL != "https://eu.example" {
		t.Errorf("discovery should not move off a region that did not fail, got %q", cfg.ServerURL)
	}

	// A genuine connection loss still cools the region down and moves discovery.
	resetCooldowns(t)
	cfg = newCfg()
	excludeFailedRegion(cfg, nil, "https://eu.example", false, false)
	if _, present := cooldowns.filter(cfg.Regions)["eu"]; present {
		t.Error("a region whose connection was lost must be excluded from the candidate set")
	}
	if cfg.ServerURL != "https://central.example" {
		t.Errorf("discovery should move to central after a real failure, got %q", cfg.ServerURL)
	}
}

// TestExcludeFailedRegionAfterFailbackKeepsTwoRegionCaseSane covers the sharpest edge of
// #1137. With two regions, cooling down both the primary (by the failed failback) and the
// fallback (by the failover path) empties the candidate set, and regionCooldowns.filter
// then returns the unfiltered map -- so the client could re-elect the primary whose
// failback had just failed, which is the loop #1121 exists to prevent.
func TestExcludeFailedRegionAfterFailbackKeepsTwoRegionCaseSane(t *testing.T) {
	resetCooldowns(t)

	cfg := &config.ClientConfig{
		Region:    "eu",
		ServerURL: "https://eu.example",
		Regions:   map[string]string{"eu": "https://eu.example", "apac": "https://apac.example"},
	}

	// The failed failback cools the primary, as it should.
	cooldowns.exclude("https://apac.example", regionFailoverCooldown)
	excludeFailedRegion(cfg, nil, "https://eu.example", true, false)

	candidates := cooldowns.filter(cfg.Regions)
	if _, present := candidates["apac"]; present {
		t.Fatal("the primary whose failback failed must stay excluded")
	}
	if _, present := candidates["eu"]; !present {
		t.Fatal("expected 'eu' to remain a candidate")
	}
	if len(candidates) != 1 {
		t.Errorf("expected exactly one candidate, got %v -- an empty set would trip filter's unfiltered fallback", candidates)
	}
}

// TestAttemptRegistrationClassifiesFailures is the regression test for #1120: the
// handshake must report failures instead of terminating the process, and must mark a
// 403 as terminal so failover does not pointlessly retry it against every region.
func TestAttemptRegistrationClassifiesFailures(t *testing.T) {
	t.Run("gateway 5xx is retryable", func(t *testing.T) {
		srv := registrationServer(t, http.StatusBadGateway, `{}`, nil)

		cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
		resp, failure := attemptRegistration(context.Background(), cfg, nil, "sub", nil)
		if failure == nil {
			t.Fatalf("expected a failure for HTTP 502, got response %+v", resp)
		}
		if failure.terminal {
			t.Errorf("a gateway 5xx must be retryable on another region, got terminal=true")
		}
	})

	t.Run("undecodable gateway error is retryable", func(t *testing.T) {
		// A 502 from a reverse proxy in front of the gateway returns an HTML error
		// page, not JSON. RegisterTunnel fails at the decode step before it ever looks
		// at the status code, producing an error that matches none of the gateway
		// patterns -- which is precisely the case that used to reach log.Fatalf.
		srv := registrationServer(t, http.StatusBadGateway, `<html>502 Bad Gateway</html>`, nil)

		cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
		_, failure := attemptRegistration(context.Background(), cfg, nil, "sub", nil)
		if failure == nil {
			t.Fatalf("expected a failure for an undecodable 502 body")
		}
		if failure.terminal {
			t.Errorf("an undecodable gateway response must stay retryable, got terminal=true")
		}
	})

	t.Run("403 is terminal", func(t *testing.T) {
		srv := registrationServer(t, http.StatusForbidden, `{"error":"subdomain reserved by another user"}`, nil)

		cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
		_, failure := attemptRegistration(context.Background(), cfg, nil, "sub", nil)
		if failure == nil {
			t.Fatalf("expected a failure for HTTP 403")
		}
		if !failure.terminal {
			t.Errorf("a 403 reservation/limit rejection must be terminal, got terminal=false")
		}
		if len(failure.advice) == 0 {
			t.Errorf("expected portal guidance to be attached to a 403 failure")
		}
	})

	t.Run("success", func(t *testing.T) {
		srv := registrationServer(t, http.StatusOK, `{"status":"success","session_token":"tok","subdomain_prefix":"sub"}`, nil)

		cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
		resp, failure := attemptRegistration(context.Background(), cfg, nil, "sub", nil)
		if failure != nil {
			t.Fatalf("expected success, got failure %v", failure.err)
		}
		if resp.SessionToken != "tok" {
			t.Errorf("expected session token 'tok', got %q", resp.SessionToken)
		}
	})
}

// TestReregisterAcrossRegionsMovesOn checks that a region whose registration fails is
// abandoned for a different one, rather than the same broken gateway being retried
// until the attempt budget runs out.
func TestReregisterAcrossRegionsMovesOn(t *testing.T) {
	resetCooldowns(t)
	shortenBackoff(t)

	var badHits, goodHits int32
	badSrv := registrationServer(t, http.StatusBadGateway, `{}`, &badHits)
	goodSrv := registrationServer(t, http.StatusOK,
		`{"status":"success","session_token":"tok","subdomain_prefix":"sub"}`, &goodHits)

	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	defer func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave }()
	fetchRemoteRegionsFn = func(_ context.Context, c *config.ClientConfig) {
		c.Regions = map[string]string{"bad": badSrv.URL, "good": goodSrv.URL}
	}
	saveRegionCacheFn = func(string, string, bool, []string) {}

	cfg := &config.ClientConfig{ServerURL: badSrv.URL, AuthToken: "t"}
	resp, ok, _ := reregisterAcrossRegions(context.Background(), cfg, nil, "sub", nil)
	if !ok {
		t.Fatalf("expected registration to succeed on the healthy region")
	}
	if resp.SessionToken != "tok" {
		t.Errorf("expected the healthy region's response, got %+v", resp)
	}
	if cfg.Region != "good" {
		t.Errorf("expected to end up on 'good', got %q", cfg.Region)
	}
	// Whichever region was elected first, the broken one must never be retried after
	// failing -- one attempt at most, then it is cooled down and skipped.
	if got := atomic.LoadInt32(&badHits); got > 1 {
		t.Errorf("broken region should be tried at most once then cooled down, got %d attempts", got)
	}
}

// TestReregisterAcrossRegionsStopsOnTerminal makes sure a 403 is not retried against
// every remaining region, since none of them can satisfy it.
func TestReregisterAcrossRegionsStopsOnTerminal(t *testing.T) {
	resetCooldowns(t)
	shortenBackoff(t)

	var hits int32
	srv := registrationServer(t, http.StatusForbidden, `{"error":"subdomain reserved"}`, &hits)

	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	defer func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave }()
	fetchRemoteRegionsFn = func(_ context.Context, c *config.ClientConfig) {
		c.Regions = map[string]string{"a": srv.URL, "b": srv.URL}
	}
	saveRegionCacheFn = func(string, string, bool, []string) {}

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	_, ok, refused := reregisterAcrossRegions(context.Background(), cfg, nil, "sub", nil)
	if ok {
		t.Fatalf("expected a terminal 403 to abort the failover")
	}
	if !refused {
		t.Error("a terminal stop must be reported as refused, not as every region exhausted")
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("expected a terminal failure to stop after one attempt, got %d", got)
	}
}

// failingThenHealthy is a gateway whose first `failures` registrations answer 502 and every one
// after that succeeds -- an outage across every region that later ends.
func failingThenHealthy(t *testing.T, failures int32, hits *int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if atomic.AddInt32(hits, 1) <= failures {
			w.WriteHeader(http.StatusBadGateway)
			if _, err := w.Write([]byte(`{}`)); err != nil {
				t.Errorf("writing the 502 body: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"status":"success","session_token":"tok","subdomain_prefix":"sub"}`)); err != nil {
			t.Errorf("writing the registration response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// An outage across every region used to end the client after four attempts (~9s), and a share
// stayed offline for two days until someone restarted it (#2710). Every candidate failing must
// now start another round, re-electing each time, until a gateway accepts the tunnel.
func TestReregisterAcrossRegionsOutlivesAnOutageOfEveryRegion(t *testing.T) {
	resetCooldowns(t)
	shortenBackoff(t)

	// Twice the old budget, so a bounded loop cannot reach the success by luck.
	const failures = 8
	var hits int32
	srv := failingThenHealthy(t, failures, &hits)

	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	defer func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave }()
	fetchRemoteRegionsFn = func(_ context.Context, c *config.ClientConfig) {
		c.Regions = map[string]string{"a": srv.URL, "b": srv.URL}
	}
	saveRegionCacheFn = func(string, string, bool, []string) {}

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	resp, ok, refused := reregisterAcrossRegions(context.Background(), cfg, nil, "sub", nil)
	if !ok {
		t.Fatalf("failover gave up after %d attempts; it must keep retrying until a gateway answers", atomic.LoadInt32(&hits))
	}
	if refused {
		t.Error("an outage is not a refusal")
	}
	if resp.SessionToken != "tok" {
		t.Errorf("expected the recovered gateway's session, got %+v", resp)
	}
	if got := atomic.LoadInt32(&hits); got != failures+1 {
		t.Errorf("expected %d attempts (every failure, then the success), got %d", failures+1, got)
	}
}

// Retrying without a limit must still end when the client is stopped -- promptly, from inside
// the pause between attempts, which is where an outage spends nearly all its time -- and must not
// be reported as a refusal. The pause is an hour so that only an interruptible wait can pass.
func TestReregisterAcrossRegionsStopsWhenTheClientStops(t *testing.T) {
	resetCooldowns(t)
	orig := failoverRetryBackoff
	failoverRetryBackoff = time.Hour
	t.Cleanup(func() { failoverRetryBackoff = orig })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var hits int32
	firstAttempt := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if atomic.AddInt32(&hits, 1) == 1 {
			close(firstAttempt)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		if _, err := w.Write([]byte(`{"status":"error","error":"bad gateway"}`)); err != nil {
			t.Errorf("writing the 502 body: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	origFetch, origSave := fetchRemoteRegionsFn, saveRegionCacheFn
	defer func() { fetchRemoteRegionsFn, saveRegionCacheFn = origFetch, origSave }()
	fetchRemoteRegionsFn = func(_ context.Context, c *config.ClientConfig) {
		c.Regions = map[string]string{"a": srv.URL, "b": srv.URL}
	}
	saveRegionCacheFn = func(string, string, bool, []string) {}

	type result struct{ ok, refused bool }
	out := make(chan result, 1)
	go func() {
		cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
		_, ok, refused := reregisterAcrossRegions(ctx, cfg, nil, "sub", nil)
		out <- result{ok, refused}
	}()

	<-firstAttempt
	time.Sleep(50 * time.Millisecond) // into the hour-long pause
	cancel()

	select {
	case r := <-out:
		if r.ok || r.refused {
			t.Errorf("a stopped client must return ok=false refused=false, got ok=%v refused=%v", r.ok, r.refused)
		}
		if got := atomic.LoadInt32(&hits); got != 1 {
			t.Errorf("expected no attempt after the stop, got %d in all", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("failover did not notice the stop during its pause between attempts")
	}
}

func TestRewriteRemotes(t *testing.T) {
	regResp := &client.RegisterResponse{
		Remotes: []string{"60000:0.0.0.0:8080:8080"},
	}
	portMap := map[int]int{
		8080: 8080,
	}

	rewriteRemotes(regResp, portMap)
	if len(regResp.Remotes) != 1 {
		t.Errorf("Expected 1 remote")
	}
	if regResp.Remotes[0] != "60000:0.0.0.0:8080:8080" {
		t.Errorf("Expected rewritten remote, got %s", regResp.Remotes[0])
	}
}

func TestResolvePortsAndMappings(t *testing.T) {
	oldPortsStr := *portsStr
	*portsStr = ""
	defer func() { *portsStr = oldPortsStr }()
	cfg := &config.ClientConfig{
		Ports: []int{8080},
	}

	mappings := mustResolvePorts(t, cfg)
	if len(mappings) != 1 {
		t.Errorf("Expected 1 mapping")
	}
}

func TestOverrideConfigWithFlags(t *testing.T) {
	// Reset flags explicitly for tests
	origServer := *serverURL
	origInsecure := *insecureSkipVerify
	defer func() {
		*serverURL = origServer
		*insecureSkipVerify = origInsecure
	}()

	*serverURL = "https://test-override.com"
	*insecureSkipVerify = true

	cfg := &config.ClientConfig{
		ServerURL:          "https://default.com",
		InsecureSkipVerify: false,
	}

	overrideConfigWithFlags(cfg)

	if cfg.ServerURL != "https://test-override.com" {
		t.Errorf("Expected ServerURL override to be https://test-override.com, got %s", cfg.ServerURL)
	}
	if !cfg.InsecureSkipVerify {
		t.Errorf("Expected InsecureSkipVerify override to be true, got %v", cfg.InsecureSkipVerify)
	}
}

// Asserts on WHY the child exited, not merely that it did (#1716).
//
// The original assertion was "the child exited non-zero", which every one of these satisfies
// identically: bandwidth validation rejecting the value (the intended behaviour), main()
// exiting because no gateway is configured, a panic, flag parsing refusing an argument, or
// the test binary not existing at all -- that last one being a real occurrence, since
// concurrent `make test` runs used to delete each other's binary at the shared path (#1714).
//
// So it could not distinguish the feature working from the feature being absent, and would
// have kept passing had bandwidth validation been deleted outright.
func TestMain_ValidationFailure(t *testing.T) {
	if os.Getenv("BE_CRASHER_VALIDATION") == "1" {
		*bandwidth = "invalid"
		main()
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=TestMain_ValidationFailure")
	cmd.Env = append(os.Environ(),
		"BE_CRASHER_VALIDATION=1",
		// The child has to get PAST the earlier fatals to reach bandwidth validation, and
		// this is the part the original test missed: with none of this set, main() exits at
		// "No tunnel server configured" and the old assertion counted that as a pass. The
		// address is deliberately unreachable -- registration never has to succeed, the run
		// only has to reach the validation, and a refused connection gets there fastest.
		"LFT_SERVER_URL=http://127.0.0.1:1",
		// Explicit ports skip auto-discovery, which would otherwise shell out to `docker ps`
		// and probe live listeners -- slow, and dependent on whatever happens to be running
		// on the machine.
		"LFT_CLIENT_PORTS=8080",
	)
	output, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("child exited %v, want a non-zero exit status.\nOutput:\n%s", err, output)
	}

	// The specific message from the bandwidth validation path. Without this the test passes
	// for any early exit, which is the whole defect.
	const want = "Invalid bandwidth value"
	if !strings.Contains(string(output), want) {
		t.Fatalf("child exited non-zero, but not because of bandwidth validation.\n"+
			"want output containing %q\ngot:\n%s", want, output)
	}
}

// The failback prober only knows the primary is answering. The cooldown knows whether we left
// it deliberately, and that is the difference between returning to a recovered gateway and
// being dragged back onto one that just told us to go (#1310).
func TestCoolingDown_ReportsADeliberateDeparture(t *testing.T) {
	resetCooldowns(t)

	primary := "http://tunnel.lfr-demo.se"
	if cooling, _ := cooldowns.coolingDown(primary); cooling {
		t.Fatal("nothing has happened yet; the primary must not be on cooldown")
	}

	// What a planned move does: excludeFailedRegion with planned=true.
	cooldowns.exclude(primary, plannedShutdownCooldown)

	cooling, remaining := cooldowns.coolingDown(primary)
	if !cooling {
		t.Fatal("a gateway we deliberately left is not reported as cooling down, so failback would return to it immediately")
	}
	if remaining <= 0 || remaining > plannedShutdownCooldown {
		t.Errorf("remaining = %v, want 0 < n <= %v", remaining, plannedShutdownCooldown)
	}
}

// Keyed on the gateway host, so the alias a region happens to be advertised under cannot let
// a client back onto the same box -- the same trap as #1166.
func TestCoolingDown_IsKeyedOnTheGatewayNotTheName(t *testing.T) {
	resetCooldowns(t)

	cooldowns.exclude("http://tunnel.lfr-demo.se", plannedShutdownCooldown)

	if cooling, _ := cooldowns.coolingDown("https://tunnel.lfr-demo.se"); !cooling {
		t.Error("the same gateway on another scheme was not recognised as cooling down")
	}
	if cooling, _ := cooldowns.coolingDown("http://in.lfr-demo.se"); cooling {
		t.Error("an unrelated gateway was reported as cooling down")
	}
}

// An expired cooldown must stop holding the client away, or a client that moved off during a
// nightly stop would never go home.
func TestCoolingDown_ExpiresAndAllowsFailback(t *testing.T) {
	resetCooldowns(t)

	primary := "http://tunnel.lfr-demo.se"
	cooldowns.exclude(primary, time.Millisecond)
	time.Sleep(10 * time.Millisecond)

	if cooling, remaining := cooldowns.coolingDown(primary); cooling {
		t.Errorf("an expired cooldown still blocks failback (%v remaining)", remaining)
	}
}

// Reconnecting to a gateway clears its cooldown, so a client that returned by any route is not
// then told it may not be there.
func TestCoolingDown_ClearedOnReconnect(t *testing.T) {
	resetCooldowns(t)

	primary := "http://tunnel.lfr-demo.se"
	cooldowns.exclude(primary, plannedShutdownCooldown)
	cooldowns.clear(primary)

	if cooling, _ := cooldowns.coolingDown(primary); cooling {
		t.Error("a cooldown survived a successful reconnection to that gateway")
	}
}

// --- #1710: the discovery branches of resolvePortsAndMappings ---
//
// DefaultClientConfig used to seed Ports with []int{8080}, so cfg.Ports was never empty and
// the workspace/auto-discovery branches below could not be reached by any user who had not
// written an explicit `ports: []` into their config file. These tests pin each of the three
// cases the fix has to keep straight: explicit ports still win, an unset list reaches
// discovery, and 8080 is still what you get when discovery finds nothing.

type portDiscoverySpies struct {
	workspaceChecked int
	workspaceScanned int
	autoDiscovered   int
}

// stubPortDiscovery replaces the three discovery seams for the duration of a test and
// returns the call counters. Every seam defaults to "would fail the test if reached"
// behaviour that the caller overrides as needed.
func stubPortDiscovery(t *testing.T) *portDiscoverySpies {
	t.Helper()
	oldIs, oldDetect, oldAuto := isLiferayWorkspace, detectWorkspacePorts, autoDiscoverTarget
	t.Cleanup(func() {
		isLiferayWorkspace, detectWorkspacePorts, autoDiscoverTarget = oldIs, oldDetect, oldAuto
	})
	return &portDiscoverySpies{}
}

// TestResolvePortsAndMappings_ExplicitConfigPortsSkipDiscovery — the user who wrote
// `ports:` in their config file. Nothing about discovery may run for them.
func TestResolvePortsAndMappings_ExplicitConfigPortsSkipDiscovery(t *testing.T) {
	spies := stubPortDiscovery(t)
	isLiferayWorkspace = func(string) bool { spies.workspaceChecked++; return true }
	detectWorkspacePorts = func(string) ([]client.PortMapping, error) {
		spies.workspaceScanned++
		return nil, nil
	}
	autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) {
		spies.autoDiscovered++
		return nil, nil
	}

	oldPortsStr := *portsStr
	*portsStr = ""
	defer func() { *portsStr = oldPortsStr }()

	mappings := mustResolvePorts(t, &config.ClientConfig{Ports: []int{9090, 7070}})

	if spies.workspaceChecked != 0 || spies.workspaceScanned != 0 || spies.autoDiscovered != 0 {
		t.Fatalf("explicit ports must skip discovery entirely, got %+v", *spies)
	}
	if len(mappings) != 2 {
		t.Fatalf("expected 2 mappings, got %d (%+v)", len(mappings), mappings)
	}
	if mappings[0].LocalPort != 9090 || mappings[0].NameSuffix != "" {
		t.Errorf("expected primary 9090 with no suffix, got %+v", mappings[0])
	}
	if mappings[1].LocalPort != 7070 || mappings[1].NameSuffix != "7070" {
		t.Errorf("expected secondary 7070 suffixed \"7070\", got %+v", mappings[1])
	}
}

// TestResolvePortsAndMappings_ExplicitFlagSkipsDiscovery — the -ports flag wins over an
// unset config, and still skips discovery.
func TestResolvePortsAndMappings_ExplicitFlagSkipsDiscovery(t *testing.T) {
	spies := stubPortDiscovery(t)
	isLiferayWorkspace = func(string) bool { spies.workspaceChecked++; return true }
	detectWorkspacePorts = func(string) ([]client.PortMapping, error) {
		spies.workspaceScanned++
		return nil, nil
	}
	autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) {
		spies.autoDiscovered++
		return nil, nil
	}

	oldPortsStr := *portsStr
	*portsStr = "3000"
	defer func() { *portsStr = oldPortsStr }()

	mappings := mustResolvePorts(t, &config.ClientConfig{})

	if spies.workspaceChecked != 0 || spies.workspaceScanned != 0 || spies.autoDiscovered != 0 {
		t.Fatalf("-ports must skip discovery entirely, got %+v", *spies)
	}
	if len(mappings) != 1 || mappings[0].LocalPort != 3000 {
		t.Fatalf("expected a single mapping on 3000, got %+v", mappings)
	}
}

// TestResolvePortsAndMappings_UnsetReachesWorkspaceScan — the bug in #1710. An unset port
// list inside a Liferay workspace must reach DetectWorkspacePorts.
func TestResolvePortsAndMappings_UnsetReachesWorkspaceScan(t *testing.T) {
	spies := stubPortDiscovery(t)
	isLiferayWorkspace = func(string) bool { spies.workspaceChecked++; return true }
	detectWorkspacePorts = func(string) ([]client.PortMapping, error) {
		spies.workspaceScanned++
		return []client.PortMapping{
			{LocalPort: 8080},
			{LocalPort: 3000, NameSuffix: "my-remote-app"},
		}, nil
	}
	autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) {
		spies.autoDiscovered++
		return nil, nil
	}

	oldPortsStr := *portsStr
	*portsStr = ""
	defer func() { *portsStr = oldPortsStr }()

	mappings := mustResolvePorts(t, &config.ClientConfig{})

	if spies.workspaceScanned != 1 {
		t.Fatalf("workspace scan unreachable: DetectWorkspacePorts called %d times", spies.workspaceScanned)
	}
	if spies.autoDiscovered != 0 {
		t.Errorf("a workspace must not also run host auto-discovery")
	}
	if len(mappings) != 2 || mappings[1].NameSuffix != "my-remote-app" {
		t.Fatalf("expected the scan's mappings to be used, got %+v", mappings)
	}
}

// TestResolvePortsAndMappings_ScansARealWorkspaceOnDisk exercises the genuine
// IsLiferayWorkspace/DetectWorkspacePorts pair against real files -- no seams stubbed -- so
// that a change which reconnects the branch but breaks the scan still fails.
func TestResolvePortsAndMappings_ScansARealWorkspaceOnDisk(t *testing.T) {
	workspace := t.TempDir()
	extDir := filepath.Join(workspace, "client-extensions", "my-remote-app")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatalf("failed to build workspace fixture: %v", err)
	}
	yaml := "my-remote-app:\n    name: My Remote App\n    type: customElement\n    port: 4001\n"
	if err := os.WriteFile(filepath.Join(extDir, "client-extension.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatalf("failed to write client-extension.yaml: %v", err)
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to read cwd: %v", err)
	}
	if err := os.Chdir(workspace); err != nil {
		t.Fatalf("failed to chdir into the workspace fixture: %v", err)
	}
	t.Cleanup(func() {
		// Checked rather than discarded: a chdir that silently failed to restore would
		// leave every later test in this binary running from the temp workspace.
		if cerr := os.Chdir(cwd); cerr != nil {
			t.Errorf("failed to restore the working directory: %v", cerr)
		}
	})

	oldPortsStr := *portsStr
	*portsStr = ""
	defer func() { *portsStr = oldPortsStr }()

	// An unset Ports list, exactly as DefaultClientConfig now produces it.
	mappings := mustResolvePorts(t, &config.ClientConfig{})

	if len(mappings) != 2 {
		t.Fatalf("expected 8080 plus the client extension's port, got %+v", mappings)
	}
	if mappings[0].LocalPort != 8080 || mappings[0].NameSuffix != "" {
		t.Errorf("8080 must stay the primary mapping so existing public URLs do not move, got %+v", mappings[0])
	}
	if mappings[1].LocalPort != 4001 || mappings[1].NameSuffix != "my-remote-app" {
		t.Errorf("expected the client extension on 4001 suffixed \"my-remote-app\", got %+v", mappings[1])
	}
}

// TestResolvePortsAndMappings_UnsetReachesAutoDiscovery — outside a workspace, an unset
// port list must reach AutoDiscoverTarget.
func TestResolvePortsAndMappings_UnsetReachesAutoDiscovery(t *testing.T) {
	spies := stubPortDiscovery(t)
	isLiferayWorkspace = func(string) bool { spies.workspaceChecked++; return false }
	detectWorkspacePorts = func(string) ([]client.PortMapping, error) {
		spies.workspaceScanned++
		return nil, nil
	}
	autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) {
		spies.autoDiscovered++
		return &client.AutoDiscoverResult{Host: "localhost", Ports: []int{8080, 3000}, Type: "Docker (LDM)"}, nil
	}

	oldPortsStr := *portsStr
	*portsStr = ""
	defer func() { *portsStr = oldPortsStr }()

	mappings := mustResolvePorts(t, &config.ClientConfig{})

	if spies.autoDiscovered != 1 {
		t.Fatalf("auto-discovery unreachable: AutoDiscoverTarget called %d times", spies.autoDiscovered)
	}
	if spies.workspaceScanned != 0 {
		t.Errorf("a non-workspace directory must not run the client-extension scan")
	}
	if len(mappings) != 2 || mappings[0].LocalPort != 8080 || mappings[1].LocalPort != 3000 {
		t.Fatalf("expected the discovered ports to be used, got %+v", mappings)
	}
	if mappings[1].NameSuffix != "3000" {
		t.Errorf("expected the secondary discovered port to be suffixed \"3000\", got %q", mappings[1].NameSuffix)
	}
}

// TestResolvePortsAndMappings_DefaultsTo8080WhenNothingIsDiscovered is the compatibility
// guarantee: the user who has no config file, passes no flag and is not in a workspace
// still ends up on 8080 whenever discovery turns up nothing.
func TestResolvePortsAndMappings_DefaultsTo8080WhenNothingIsDiscovered(t *testing.T) {
	cases := []struct {
		name       string
		result     *client.AutoDiscoverResult
		discoveErr error
	}{
		{name: "nothing found", result: nil},
		{name: "discovery failed", discoveErr: errDiscoveryForTest},
		{name: "result with no ports", result: &client.AutoDiscoverResult{Host: "localhost"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubPortDiscovery(t)
			isLiferayWorkspace = func(string) bool { return false }
			detectWorkspacePorts = func(string) ([]client.PortMapping, error) { return nil, nil }
			autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) { return tc.result, tc.discoveErr }

			oldPortsStr := *portsStr
			*portsStr = ""
			defer func() { *portsStr = oldPortsStr }()

			mappings := mustResolvePorts(t, &config.ClientConfig{})

			if len(mappings) != 1 || mappings[0].LocalPort != 8080 || mappings[0].NameSuffix != "" {
				t.Fatalf("expected the unchanged 8080 default, got %+v", mappings)
			}
		})
	}
}

// TestResolvePortsAndMappings_DefaultsTo8080WhenTheWorkspaceScanFails — same guarantee on
// the workspace side.
func TestResolvePortsAndMappings_DefaultsTo8080WhenTheWorkspaceScanFails(t *testing.T) {
	stubPortDiscovery(t)
	isLiferayWorkspace = func(string) bool { return true }
	detectWorkspacePorts = func(string) ([]client.PortMapping, error) { return nil, errDiscoveryForTest }
	autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) { return nil, nil }

	oldPortsStr := *portsStr
	*portsStr = ""
	defer func() { *portsStr = oldPortsStr }()

	mappings := mustResolvePorts(t, &config.ClientConfig{})

	if len(mappings) != 1 || mappings[0].LocalPort != 8080 {
		t.Fatalf("expected the 8080 fallback after a failed scan, got %+v", mappings)
	}
}

var errDiscoveryForTest = errors.New("discovery unavailable")

// --- #1735: which source of the target host wins ---
//
// Precedence, from docs/client_configuration.md "Precedence": built-in default <
// config file < environment < flag. Auto-discovery sits below all three -- it fills the
// host in only when nobody supplied one, exactly as it already does for `ports`.
//
// The guard that implements this used to read `*targetHost == "localhost"`, the opposite
// of its own comment. Because the flag defaults to "" it fired only for `-target-host
// localhost` (the one case it had to skip) and never otherwise, so it passed every test
// in this file while being incapable of doing anything at all. These tests fail on that
// condition rather than merely tolerating it.

// withTargetHostFlag sets the -target-host flag value for one test and restores it after,
// mirroring how the tests above drive *portsStr.
func withTargetHostFlag(t *testing.T, val string) {
	t.Helper()
	old := *targetHost
	*targetHost = val
	t.Cleanup(func() { *targetHost = old })
}

// stubDiscoveryReturning wires the seams so resolvePortsAndMappings reaches auto-discovery
// and gets back a result on the given host.
func stubDiscoveryReturning(t *testing.T, host string) {
	t.Helper()
	stubPortDiscovery(t)
	isLiferayWorkspace = func(string) bool { return false }
	detectWorkspacePorts = func(string) ([]client.PortMapping, error) { return nil, nil }
	autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) {
		return &client.AutoDiscoverResult{Host: host, Ports: []int{8080}, Type: "Docker (LDM)"}, nil
	}

	oldPortsStr := *portsStr
	*portsStr = ""
	t.Cleanup(func() { *portsStr = oldPortsStr })
}

// TestResolvePortsAndMappings_TargetHostPrecedence walks the four combinations of
// "-target-host given" x "config file gave a target_host", plus the two degenerate
// discovery results, through the real overrideConfigWithFlags so the chain under test is
// the one main() actually runs.
//
// The environment variable has no case of its own on purpose: LFT_TARGET_HOST is applied
// by config.LoadClientConfig, which writes the same cfg.TargetHost field the config file
// does, so by the time resolvePortsAndMappings sees it the two are the same input. The
// "config file only" case covers both.
func TestResolvePortsAndMappings_TargetHostPrecedence(t *testing.T) {
	const discovered = "ldm-container"

	cases := []struct {
		name           string
		flag           string // -target-host, "" meaning not passed
		fromConfigFile string // target_host: in the config file (or LFT_TARGET_HOST)
		discoveredHost string
		want           string
		why            string
	}{
		{
			name:           "nobody said: discovery fills it in",
			discoveredHost: discovered,
			want:           discovered,
			why:            "with no flag, no environment and no config file, the discovered host is the only thing anyone knows",
		},
		{
			name:           "config file wins over discovery",
			fromConfigFile: "liferay",
			discoveredHost: discovered,
			want:           "liferay",
			why:            "a configured target_host is an explicit choice; discovery must not clobber it",
		},
		{
			name:           "flag wins over discovery",
			flag:           "my-project.local",
			discoveredHost: discovered,
			want:           "my-project.local",
			why:            "-target-host is the highest-priority source in the documented chain",
		},
		{
			name:           "flag wins over both the config file and discovery",
			flag:           "my-project.local",
			fromConfigFile: "liferay",
			discoveredHost: discovered,
			want:           "my-project.local",
			why:            "flags override the config file, and discovery overrides neither",
		},
		{
			name:           "an explicit -target-host localhost survives discovery",
			flag:           "localhost",
			discoveredHost: discovered,
			want:           "localhost",
			why:            "this is the one case the old `*targetHost == \"localhost\"` guard acted on, and it is precisely the case that must be left alone",
		},
		{
			name:           "a discovered localhost is applied as the IPv4 literal",
			discoveredHost: "localhost",
			want:           "127.0.0.1",
			why:            "localhost commonly resolves to ::1 first, and a filtered ::1 turns the dialer's fallback into a hang -- the rest of the client dials 127.0.0.1 for the same reason",
		},
		{
			name:           "a discovered hostname that is not localhost is applied verbatim",
			discoveredHost: "ldm-container",
			want:           "ldm-container",
			why:            "normalisation is for the literal \"localhost\" only; rewriting a real hostname would send traffic somewhere else entirely",
		},
		{
			name:           "a discovery result with no host leaves the field empty",
			discoveredHost: "",
			want:           "",
			why:            "an empty discovered host is not a host; NewInterceptorEngine's 127.0.0.1 default handles it from here",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubDiscoveryReturning(t, tc.discoveredHost)
			withTargetHostFlag(t, tc.flag)

			// Start from what LoadClientConfig would have produced, then run the real
			// flag override -- the same two steps main() performs before it resolves
			// ports (main.go: overrideConfigWithFlags, then resolvePortsAndMappings).
			cfg := &config.ClientConfig{TargetHost: tc.fromConfigFile}
			overrideConfigWithFlags(cfg)

			mustResolvePorts(t, cfg)

			if cfg.TargetHost != tc.want {
				t.Errorf("TargetHost = %q, want %q -- %s", cfg.TargetHost, tc.want, tc.why)
			}
		})
	}
}

// TestResolvePortsAndMappings_TargetHostUntouchedWithoutDiscovery pins the other half of
// the contract: the branches that never consult discovery must not rewrite the host
// either. Without this, a guard placed one scope too high would still pass the table
// above.
func TestResolvePortsAndMappings_TargetHostUntouchedWithoutDiscovery(t *testing.T) {
	t.Run("explicit ports skip discovery", func(t *testing.T) {
		stubDiscoveryReturning(t, "ldm-container")
		withTargetHostFlag(t, "")

		cfg := &config.ClientConfig{Ports: []int{9090}}
		mustResolvePorts(t, cfg)

		if cfg.TargetHost != "" {
			t.Errorf("TargetHost = %q, want empty -- explicit ports skip discovery, so nothing may set a host", cfg.TargetHost)
		}
	})

	t.Run("a workspace scan does not set a host", func(t *testing.T) {
		stubPortDiscovery(t)
		isLiferayWorkspace = func(string) bool { return true }
		detectWorkspacePorts = func(string) ([]client.PortMapping, error) {
			return []client.PortMapping{{LocalPort: 8080}}, nil
		}
		autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) {
			t.Error("a workspace must not run host auto-discovery")
			return nil, nil
		}

		oldPortsStr := *portsStr
		*portsStr = ""
		t.Cleanup(func() { *portsStr = oldPortsStr })
		withTargetHostFlag(t, "")

		cfg := &config.ClientConfig{}
		mustResolvePorts(t, cfg)

		if cfg.TargetHost != "" {
			t.Errorf("TargetHost = %q, want empty -- the workspace scan reports ports, not hosts", cfg.TargetHost)
		}
	})
}

// TestNormalizeDiscoveredHost pins the normalisation on its own, including everything it
// must leave alone. The wider precedence table above exercises it through
// resolvePortsAndMappings; this covers the values that never come out of AutoDiscoverTarget
// today but would be silently corrupted if the check were ever widened to "is this
// loopback" -- which is exactly the tempting generalisation.
func TestNormalizeDiscoveredHost(t *testing.T) {
	cases := []struct {
		in, want, why string
	}{
		{"localhost", "127.0.0.1", "the one value that is rewritten: dial the IPv4 literal, not a name that may resolve to ::1 first"},
		{"127.0.0.1", "127.0.0.1", "already the literal; nothing to do"},
		{"::1", "::1", "an explicitly chosen IPv6 loopback is a choice, not a mistake to correct"},
		{"ldm-container", "ldm-container", "a Docker container name must reach that container"},
		{"localhost.localdomain", "localhost.localdomain", "a real FQDN that merely starts with the same eight characters"},
		{"LOCALHOST", "LOCALHOST", "exact equality only -- a case-folded match would be a wider rule than the one justified"},
		{"", "", "no host is not a host"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			if got := normalizeDiscoveredHost(tc.in); got != tc.want {
				t.Errorf("normalizeDiscoveredHost(%q) = %q, want %q -- %s", tc.in, got, tc.want, tc.why)
			}
		})
	}
}

// TestResolvePortsAndMappings_RefusesAnAmbiguousDiscovery -- two candidate containers (#2462).
// The refusal must reach the user; falling through to the 8080 default would publish what is very
// likely one of the two anyway.
func TestResolvePortsAndMappings_RefusesAnAmbiguousDiscovery(t *testing.T) {
	stubPortDiscovery(t)
	isLiferayWorkspace = func(string) bool { return false }
	detectWorkspacePorts = func(string) ([]client.PortMapping, error) { return nil, nil }
	autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) {
		return nil, &client.AmbiguousDiscoveryError{Candidates: []client.DiscoveredContainer{
			{Name: "acme-portal", Ports: []int{8080}}, {Name: "other-project", Ports: []int{3000}},
		}}
	}

	oldPortsStr := *portsStr
	*portsStr = ""
	defer func() { *portsStr = oldPortsStr }()

	mappings, err := resolvePortsAndMappings(&config.ClientConfig{})
	if err == nil {
		t.Fatalf("expected the ambiguity to be refused, got mappings %+v", mappings)
	}
	if mappings != nil {
		t.Errorf("a refusal must publish nothing, got %+v", mappings)
	}
	if !strings.Contains(err.Error(), "other-project") || !strings.Contains(err.Error(), "-ports") {
		t.Errorf("the refusal %q does not name the candidates and the way out", err.Error())
	}
}

// TestResolvePortsAndMappings_NamesTheDiscoveredContainer -- the publish used to name a type and a
// host, never the container, so a user could not tell whose environment was being shared (#2462).
func TestResolvePortsAndMappings_NamesTheDiscoveredContainer(t *testing.T) {
	stubPortDiscovery(t)
	isLiferayWorkspace = func(string) bool { return false }
	detectWorkspacePorts = func(string) ([]client.PortMapping, error) { return nil, nil }
	autoDiscoverTarget = func() (*client.AutoDiscoverResult, error) {
		return &client.AutoDiscoverResult{Host: "localhost", Ports: []int{8080}, Type: "Docker (LDM)", Container: "acme-portal"}, nil
	}

	oldPortsStr := *portsStr
	*portsStr = ""
	defer func() { *portsStr = oldPortsStr }()

	mustResolvePorts(t, &config.ClientConfig{})
	if !strings.Contains(facts.portSource, `"acme-portal"`) {
		t.Errorf("the reported port source %q does not name the container", facts.portSource)
	}
}

// TestRecordBackgroundRefusal_ReachesTheLogATrayUserOpens -- the tray and the Windows startup
// script launch -background with no terminal, so a refusal printed before the hand-off went
// nowhere and the log still showed the previous run (#2462 review). It must be in the current
// log, with the previous run rotated aside rather than mistaken for this one.
func TestRecordBackgroundRefusal_ReachesTheLogATrayUserOpens(t *testing.T) {
	client.SetLogDir(t.TempDir())
	t.Cleanup(func() { client.SetLogDir("") })
	logPath, err := client.ClientLogPath("refused")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("the previous run\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	recordBackgroundRefusal("refused", &client.AmbiguousDiscoveryError{Candidates: []client.DiscoveredContainer{
		{Name: "acme", Ports: []int{8080}}, {Name: "other-project", Ports: []int{8081}},
	}})

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if !strings.Contains(got, "Not started") || !strings.Contains(got, "other-project on 8081") {
		t.Errorf("the log does not record the refusal:\n%s", got)
	}
	if strings.Contains(got, "the previous run") {
		t.Errorf("the previous run was not rotated aside, so it reads as this one:\n%s", got)
	}
}
