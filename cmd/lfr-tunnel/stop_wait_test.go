package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"
)

// A stopping tunnel deregisters first and cancels its session only once that returns, so -stop has
// to wait longer than the deregistration on every platform. On macOS and Linux it waited 2s against
// a 3s deregistration, and force-killed every tunnel whose gateway was slow to answer (#2714).
func TestStopWaitsCoverTheDeregistration(t *testing.T) {
	// A stop can land mid-registration: that request gets registrationStopGrace to answer, and
	// the session it returns is then signed off (#2721). Both have to fit.
	stopping := registrationStopGrace + deregisterTimeout
	if unixStopWait <= stopping {
		t.Errorf("-stop waits %s on macOS/Linux, no longer than the %s grace plus %s deregistration it has to outlast", unixStopWait, registrationStopGrace, deregisterTimeout)
	}
	if windowsStopWait <= stopRequestPoll+stopping {
		t.Errorf("-stop waits %s on Windows, no longer than one %s poll plus the %s grace and %s deregistration", windowsStopWait, stopRequestPoll, registrationStopGrace, deregisterTimeout)
	}
	// The comparison above means nothing unless the shutdown really deregisters within
	// deregisterTimeout, rather than a literal that can drift from it. The deregister lives in
	// deregisterSession since #2721, and the shutdown must go through it.
	src, err := os.ReadFile("current_session.go")
	if err != nil {
		t.Fatalf("reading current_session.go: %v", err)
	}
	body := funcSource(t, string(src), "func deregisterSession(")
	want := "context.WithTimeout(context.Background(), deregisterTimeout)"
	if n := strings.Count(body, want); n != 1 {
		t.Errorf("expected deregisterSession to be bounded by %s exactly once, found %d", want, n)
	}
	if !strings.Contains(funcSource(t, mainSource(t), "func main("), "deregisterSessionFn(serverURL, token)") {
		t.Error("the shutdown no longer signs off through deregisterSessionFn, so the bound above does not cover it")
	}
}

// Stopping the client while a failover registration is in flight must end that registration, not
// wait out registerTimeout (20s) against a gateway that accepted the connection and went quiet.
func TestFailoverAbandonsAnInFlightRegistrationWhenStopped(t *testing.T) {
	resetCooldowns(t)
	shortenBackoff(t)

	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		select {
		case arrived <- struct{}{}:
		default:
		}
		// A gateway that never answers the registration. Released by the test, not by
		// r.Context(): net/http only notices the client hanging up once the body has been read.
		<-release
	}))
	// Cleanups run last-registered first: release the handler, then Close, which waits for it.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	stubRegions(t, map[string]string{"a": srv.URL})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan bool, 1)
	go func() {
		cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
		_, ok, _ := reregisterAcrossRegions(ctx, cfg, nil, "sub", nil)
		out <- ok
	}()

	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the registration never reached the gateway")
	}
	cancel()

	select {
	case ok := <-out:
		if ok {
			t.Error("a stopped failover must not report success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("failover sat out the in-flight registration after the client was stopped")
	}
}

// hangingRegistration is a gateway that answers health checks and never answers /api/register,
// signalling on arrived when a registration reaches it.
func hangingRegistration(t *testing.T) (srv *httptest.Server, arrived chan struct{}) {
	t.Helper()
	arrived = make(chan struct{}, 1)
	release := make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv, arrived
}

// A registration the stop cut short is the client's doing, not the gateway's: no outage advice,
// and marked so every caller can skip reporting it (#2714).
func TestAStoppedRegistrationIsNotReportedAsAGatewayFailure(t *testing.T) {
	srv, arrived := hangingRegistration(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-arrived
		cancel()
	}()

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	_, failure := attemptRegistration(ctx, cfg, nil, "sub", nil)
	if failure == nil {
		t.Fatal("expected the stopped registration to fail")
	}
	if !failure.stopped {
		t.Errorf("a registration ended by the stop must be marked stopped, got: %v", failure.err)
	}
	if len(failure.advice) > 0 {
		t.Errorf("a stop must carry no outage advice, got %q", failure.advice)
	}
}

// Nor may a stop put a healthy gateway on cooldown, as if it had failed.
func TestAStoppedFailoverDoesNotCoolTheGatewayDown(t *testing.T) {
	resetCooldowns(t)
	shortenBackoff(t)
	srv, arrived := hangingRegistration(t)
	stubRegions(t, map[string]string{"a": srv.URL})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-arrived
		cancel()
	}()
	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	if _, ok, refused := reregisterAcrossRegions(ctx, cfg, nil, "sub", nil); ok || refused {
		t.Fatalf("a stopped failover must return ok=false refused=false, got ok=%v refused=%v", ok, refused)
	}
	if cooling, _ := cooldowns.coolingDown(srv.URL); cooling {
		t.Error("the stop put the gateway on failover cooldown, as if it had failed")
	}
}

// Every hook the session loop runs must give way to a stop (#2722). One left on RunHook holds the
// stop for up to hookTimeout (15s), and -stop kills the client before it signs off.
func TestSessionLoopHooksHonourTheStop(t *testing.T) {
	body := funcSource(t, mainSource(t), "func main(")
	if n := strings.Count(body, "engine.RunHook("); n != 0 {
		t.Errorf("%d hook call(s) in main() ignore the stop; use engine.RunHookContext(ctx, ...)", n)
	}
	// Every one bound to ctx -- the stop -- and nothing else. clientCtx in particular is
	// cancelled on EVERY move, so a hook given it would be skipped on each ordinary failover.
	all, bound := strings.Count(body, "RunHookContext("), strings.Count(body, "engine.RunHookContext(ctx, ")
	if all != bound {
		t.Errorf("%d of %d hook calls are bound to something other than the stop context", all-bound, all)
	}
	if bound < 4 {
		t.Errorf("found %d hook calls bound to the stop; the move path runs stopping, stopped, starting and started", bound)
	}
}
