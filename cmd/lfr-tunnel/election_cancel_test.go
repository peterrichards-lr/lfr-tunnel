package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/config"
)

// #2719: the election at the start of every failover attempt -- region-list fetch, latency probe,
// and the slower second probe -- ran to its timeouts whatever the client was told. A -stop landing
// there waited up to ~8.5s, past unixStopWait, and the process was killed before it could sign off.
// These tests hold every gateway silent, stop the client after stopAfter, and require it to notice
// within promptly -- far below any of the timeouts involved, so only a cancellable request passes.

const (
	stopAfter = 100 * time.Millisecond
	promptly  = time.Second
)

// hungGateway answers nothing until the test ends. The release is registered AFTER srv.Close, so
// it runs FIRST (cleanups are LIFO): a handler blocked on the client hanging up never sees it,
// and Close would otherwise wait on it forever.
func hungGateway(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

// healthyGateway answers the latency probe at once.
func healthyGateway(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// isolateRegionCache keeps the user's real ~/.lfr-tunnel region cache out of the election.
// Both variables: os.UserHomeDir reads USERPROFILE on Windows, HOME everywhere else.
func isolateRegionCache(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// stopSoon returns a context cancelled after stopAfter, as a -stop or Ctrl-C would cancel it.
func stopSoon(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(stopAfter, cancel)
	t.Cleanup(func() { timer.Stop(); cancel() })
	return ctx
}

func TestFetchRemoteRegionsStopsWhenTheClientStops(t *testing.T) {
	srv := hungGateway(t)
	ctx := stopSoon(t)

	start := time.Now()
	fetchRemoteRegions(ctx, &config.ClientConfig{ServerURL: srv.URL})
	if took := time.Since(start); took > promptly {
		t.Errorf("the region fetch took %s after a stop at %s; it ran to its own 2s timeout instead of the stop", took.Round(time.Millisecond), stopAfter)
	}
}

// The cache half is the one a naive fix gets wrong. One gateway answers, the other is still being
// waited on when the stop lands: without the cancelled-means-nothing rule, that is a provisional
// election of the fast gateway with the slow one recorded as unreachable -- a half-measurement
// written to the user's cache and used by the next start.
func TestResolveServerURLDecidesNothingWhenStoppedMidProbe(t *testing.T) {
	isolateRegionCache(t)
	resetCooldowns(t)
	origTimeout := regionProbeTimeout
	regionProbeTimeout = 5 * time.Second // well above promptly, so an uncancelled probe fails on time
	t.Cleanup(func() { regionProbeTimeout = origTimeout })

	// The stop lands only once the fast gateway has answered, so the half-measurement this test is
	// about always exists. A plain timer would leave that to the runner's speed: on a loaded one
	// both probes are cancelled, nothing is measured, and a regression would pass unseen.
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	answered := make(chan struct{}, 1)
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		select {
		case answered <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(fast.Close)
	go func() {
		<-answered
		time.Sleep(stopAfter) // time for the client to read the answer
		stop()
	}()
	slow := hungGateway(t)
	stubRegions(t, map[string]string{"fast": fast.URL, "slow": slow.URL})
	var saved int32
	saveRegionCacheFn = func(string, string, bool, []string) { atomic.AddInt32(&saved, 1) }

	cfg := &config.ClientConfig{ServerURL: fast.URL}
	start := time.Now()
	resolveServerURL(ctx, cfg, false)
	took := time.Since(start)

	if took > promptly {
		t.Errorf("the latency probe took %s after a stop at %s; it waited out the silent gateway", took.Round(time.Millisecond), stopAfter)
	}
	if n := atomic.LoadInt32(&saved); n != 0 {
		t.Errorf("a stopped election wrote the region cache %d time(s); the next start would trust half a measurement", n)
	}
	if cfg.Region != "" {
		t.Errorf("a stopped election chose region %q; it must choose nothing", cfg.Region)
	}
}

// The slower second probe and the unmeasured fallback exist for a client that has to register
// somewhere. A stopped one must not pick a gateway on its way out.
func TestElectWithoutAQuickAnswerChoosesNothingWhenStopped(t *testing.T) {
	origSlow := slowRegionProbeTimeout
	slowRegionProbeTimeout = 5 * time.Second
	t.Cleanup(func() { slowRegionProbeTimeout = origSlow })
	// An earlier measurement the fallback would happily use, so a missing check shows up as a choice.
	origRanking := lastProbeRanking.get()
	lastProbeRanking.record(map[string]time.Duration{"us": time.Millisecond})
	t.Cleanup(func() {
		lastProbeRanking.mu.Lock()
		lastProbeRanking.names = origRanking
		lastProbeRanking.mu.Unlock()
	})

	silent := hungGateway(t)
	cfg := &config.ClientConfig{ServerURL: silent.URL, Regions: map[string]string{"us": silent.URL}}

	start := time.Now()
	electWithoutAQuickAnswer(stopSoon(t), cfg)
	if took := time.Since(start); took > promptly {
		t.Errorf("the slow probe took %s after a stop at %s", took.Round(time.Millisecond), stopAfter)
	}
	if cfg.Region != "" {
		t.Errorf("a stopped client fell back on region %q; it must choose nothing", cfg.Region)
	}
}

// End to end, and the number #2714 is about: a stop during failover while every gateway is silent
// returns well within unixStopWait, so the process exits by itself instead of being killed.
func TestReregisterAcrossRegionsStopsDuringTheElection(t *testing.T) {
	isolateRegionCache(t)
	resetCooldowns(t)
	shortenBackoff(t)

	a, b := hungGateway(t), hungGateway(t)
	stubRegions(t, map[string]string{"a": a.URL, "b": b.URL})
	var registrations int32
	orig := registerTunnelFn
	t.Cleanup(func() { registerTunnelFn = orig })
	registerTunnelFn = func(context.Context, string, string, string, string, []client.PortMapping, int, string, map[string]string, string, string, string) (*client.RegisterResponse, error) {
		atomic.AddInt32(&registrations, 1)
		return &client.RegisterResponse{Status: "success", SessionToken: "tok"}, nil
	}

	cfg := &config.ClientConfig{ServerURL: a.URL, AuthToken: "t"}
	start := time.Now()
	_, ok, refused := reregisterAcrossRegions(stopSoon(t), cfg, nil, "sub", nil)
	took := time.Since(start)

	if took > promptly {
		t.Errorf("failover took %s to notice a stop at %s (-stop allows %s before it kills the process)", took.Round(time.Millisecond), stopAfter, unixStopWait)
	}
	if ok || refused {
		t.Errorf("a stop must end failover as ok=false refused=false, got ok=%v refused=%v", ok, refused)
	}
	if n := atomic.LoadInt32(&registrations); n != 0 {
		t.Errorf("a stopped failover still registered %d time(s) with a gateway it never measured", n)
	}
}

// The mid-session re-election probes with the same code. A session that ends while it is probing
// has nowhere to move from: it must stop with the session and propose nothing.
func TestChooseReelectionTargetStopsWithTheSession(t *testing.T) {
	resetReelectionState(t)
	resetCooldowns(t)
	origTimeout := regionProbeTimeout
	regionProbeTimeout = 5 * time.Second
	t.Cleanup(func() { regionProbeTimeout = origTimeout })

	current, candidate := healthyGateway(t), hungGateway(t)
	stubRegions(t, map[string]string{"eu": current.URL, "us": candidate.URL})

	start := time.Now()
	target := chooseReelectionTarget(stopSoon(t), current.URL, "", client.NewInterceptorEngine("", nil))
	if took := time.Since(start); took > promptly {
		t.Errorf("re-election took %s after its session ended at %s", took.Round(time.Millisecond), stopAfter)
	}
	if target != nil {
		t.Errorf("a re-election whose session had ended proposed a move to %q", target.Region)
	}
}

// The session's ranking is what a later failover that hears nothing falls back on (#2677). A
// measurement a stop cut short must not replace it: the gateways that had not answered were
// never given the chance, and the half that had would rank first next time for no reason.
func TestACancelledProbeIsNotRememberedAsTheSessionRanking(t *testing.T) {
	origRanking := lastProbeRanking.get()
	t.Cleanup(func() {
		lastProbeRanking.mu.Lock()
		lastProbeRanking.names = origRanking
		lastProbeRanking.mu.Unlock()
	})
	lastProbeRanking.record(map[string]time.Duration{"earlier": time.Millisecond})

	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	answered := make(chan struct{}, 1)
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		select {
		case answered <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(fast.Close)
	go func() {
		<-answered
		time.Sleep(stopAfter)
		stop()
	}()
	slow := hungGateway(t)

	rtts, unreachable := probeRegionLatenciesWithin(ctx, map[string]string{"fast": fast.URL, "slow": slow.URL}, 5*time.Second)
	if len(rtts) != 0 || len(unreachable) != 0 {
		t.Errorf("a cancelled probe returned a result (rtts=%v unreachable=%v); it must return nothing", rtts, unreachable)
	}
	if got := lastProbeRanking.get(); len(got) != 1 || got[0] != "earlier" {
		t.Errorf("a cancelled probe replaced the session ranking with %v", got)
	}
}
