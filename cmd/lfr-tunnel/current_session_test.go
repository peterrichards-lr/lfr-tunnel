package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/config"
)

type signedOff struct{ serverURL, token string }

// recordSignOffs replaces the deregister with a recorder, so a test can see exactly which
// sessions were signed off, and where.
func recordSignOffs(t *testing.T) func() []signedOff {
	t.Helper()
	var mu sync.Mutex
	var got []signedOff
	orig := deregisterSessionFn
	t.Cleanup(func() { deregisterSessionFn = orig })
	deregisterSessionFn = func(serverURL, token string) {
		mu.Lock()
		got = append(got, signedOff{serverURL, token})
		mu.Unlock()
	}
	return func() []signedOff {
		mu.Lock()
		defer mu.Unlock()
		return append([]signedOff(nil), got...)
	}
}

// A failover that finishes after the stop must not be applied -- and must not be left either:
// its lease is on the gateway, and the shutdown has already chosen what to sign off.
func TestACommitAfterTheStopIsRefusedAndSignedOff(t *testing.T) {
	signOffs := recordSignOffs(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newCurrentSession("https://a.example", "t0", cancel)

	url, token, first := s.beginStop()
	if url != "https://a.example" || token != "t0" || !first {
		t.Fatalf("beginStop = (%q, %q, %v), want the initial session and first=true", url, token, first)
	}
	if ctx.Err() == nil {
		t.Error("beginStop did not cancel the session loop's context; it would go on starting registrations")
	}

	if _, ok := s.commit("https://b.example", "t1"); ok {
		t.Fatal("a session committed after the stop was accepted; the shutdown has already signed off another one")
	}
	if got := signOffs(); len(got) != 1 || got[0] != (signedOff{"https://b.example", "t1"}) {
		t.Errorf("the refused session was not signed off at its own gateway: %v", got)
	}

	if _, _, again := s.beginStop(); again {
		t.Error("a second stop reported first=true")
	}
}

// The shutdown signs off what the loop last committed, at the gateway it was committed for --
// never the session it started with, and never the old token at the new gateway.
func TestTheStopSignsOffTheLastCommittedSession(t *testing.T) {
	signOffs := recordSignOffs(t)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newCurrentSession("https://a.example", "t0", cancel)

	if _, ok := s.commit("https://b.example", "t1"); !ok {
		t.Fatal("a commit before any stop was refused")
	}
	if _, ok := s.commit("https://c.example", "t2"); !ok {
		t.Fatal("a commit before any stop was refused")
	}
	if url, token, _ := s.beginStop(); url != "https://c.example" || token != "t2" {
		t.Errorf("beginStop = (%q, %q), want the last committed session (https://c.example, t2)", url, token)
	}
	if got := signOffs(); len(got) != 0 {
		t.Errorf("commits before the stop signed sessions off: %v", got)
	}
}

// The property the lock exists for, raced for real: the session loop commits in order while the
// stop lands part-way through. Every session must be accounted for exactly once -- the accepted
// ones form a prefix and the stop signs off the last of them; the refused ones form the rest, and
// each signed itself off. Run under -race in CI.
//
// The committer does not stop at a fixed count. It keeps committing until it is refused, so the
// stop always lands while commits are still arriving; with a fixed count the committer usually
// finished before the stopping goroutine even woke, and a stop that read the session outside the
// lock passed every round.
func TestEverySessionIsSignedOffExactlyOnce(t *testing.T) {
	const (
		rounds    = 200
		maxCommit = 1_000_000 // a bound for a broken commit that never refuses
	)
	for round := 0; round < rounds; round++ {
		signOffs := recordSignOffs(t)
		_, cancel := context.WithCancel(context.Background())
		s := newCurrentSession("gw-init", "tok-init", cancel)

		var accepted []bool
		var stopURL, stopToken string
		// Released after a different commit each round, so the stop lands at a different point.
		releaseAt := round % 50
		release := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < maxCommit; i++ {
				_, ok := s.commit(fmt.Sprintf("gw-%d", i), fmt.Sprintf("tok-%d", i))
				accepted = append(accepted, ok)
				if i == releaseAt {
					close(release)
				}
				if !ok && i > releaseAt {
					// Two more after the first refusal: a stop is not undone.
					for k := 1; k <= 2; k++ {
						_, again := s.commit(fmt.Sprintf("gw-%d", i+k), fmt.Sprintf("tok-%d", i+k))
						accepted = append(accepted, again)
					}
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			<-release
			stopURL, stopToken, _ = s.beginStop()
		}()
		wg.Wait()
		cancel()

		last := -1
		for i, ok := range accepted {
			if ok && i != last+1 {
				t.Fatalf("round %d: commit %d accepted after commit %d was refused; a stop is not undone", round, i, last+1)
			}
			if ok {
				last = i
			}
		}
		if last < releaseAt {
			t.Fatalf("round %d: commit %d, made before the stop was released, was refused", round, releaseAt)
		}
		wantURL, wantToken := fmt.Sprintf("gw-%d", last), fmt.Sprintf("tok-%d", last)
		if stopURL != wantURL || stopToken != wantToken {
			t.Fatalf("round %d: the stop signed off (%s, %s) but the last accepted session was (%s, %s) -- that one's lease is left behind",
				round, stopURL, stopToken, wantURL, wantToken)
		}
		got := signOffs()
		if refused := len(accepted) - (last + 1); len(got) != refused {
			t.Fatalf("round %d: %d refused sessions but %d signed off by commit: %v", round, refused, len(got), got)
		}
		for k, so := range got {
			i := last + 1 + k
			if so != (signedOff{fmt.Sprintf("gw-%d", i), fmt.Sprintf("tok-%d", i)}) {
				t.Fatalf("round %d: refused session %d was signed off as %v", round, i, so)
			}
		}
	}
}

// #2714 dropped a registration that succeeded after the stop, but left its lease on the gateway.
func TestARegistrationThatSucceedsAfterTheStopIsSignedOff(t *testing.T) {
	signOffs := recordSignOffs(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := registerTunnelFn
	t.Cleanup(func() { registerTunnelFn = orig })
	registerTunnelFn = func(context.Context, string, string, string, string, []client.PortMapping, int, string, map[string]string, string, string, string) (*client.RegisterResponse, error) {
		cancel() // the stop lands after the gateway accepted
		return &client.RegisterResponse{Status: "success", SessionToken: "late"}, nil
	}

	cfg := &config.ClientConfig{ServerURL: "https://edge.example", AuthToken: "t"}
	if _, failure := attemptRegistration(ctx, cfg, nil, "sub", nil); failure == nil || !failure.stopped {
		t.Fatalf("want a stopped failure, got %+v", failure)
	}
	if got := signOffs(); len(got) != 1 || got[0] != (signedOff{"https://edge.example", "late"}) {
		t.Errorf("the late session's lease was left on the gateway: signed off %v", got)
	}
}

// The case the review of #2721 found the stub above cannot reach: a REAL registration in flight
// when the stop lands. The gateway finishes it regardless -- its handler does not watch for the
// client hanging up -- so the lease exists. Cancelled at once, the client is left holding
// "context canceled" and no token; given registrationStopGrace, it gets the token and signs off.
func TestARegistrationInFlightAtTheStopIsSignedOff(t *testing.T) {
	signOffs := recordSignOffs(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()                           // the stop lands while the gateway is working
		time.Sleep(100 * time.Millisecond) // ...and the gateway finishes anyway
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"status":"success","session_token":"in-flight"}`)); err != nil {
			t.Errorf("writing the registration answer: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	start := time.Now()
	_, failure := attemptRegistration(ctx, cfg, nil, "sub", nil)
	if failure == nil || !failure.stopped {
		t.Fatalf("want a stopped failure, got %+v", failure)
	}
	if took := time.Since(start); took > registrationStopGrace+time.Second {
		t.Errorf("the stopped registration took %s; the grace is %s", took.Round(time.Millisecond), registrationStopGrace)
	}
	if got := signOffs(); len(got) != 1 || got[0] != (signedOff{srv.URL, "in-flight"}) {
		t.Errorf("the lease the gateway created after the stop was left behind: signed off %v", got)
	}
}

// BOUNDING for the grace: it ends a registration that does not answer in time, rather than
// waiting out registerTimeout (20s).
func TestTheRegistrationGraceIsBounded(t *testing.T) {
	recordSignOffs(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-release // a gateway that never answers
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // LIFO: released before Close waits for the handler

	start := time.Now()
	_, failure := attemptRegistration(ctx, &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}, nil, "sub", nil)
	if failure == nil || !failure.stopped {
		t.Fatalf("want a stopped failure, got %+v", failure)
	}
	if took := time.Since(start); took > registrationStopGrace+2*time.Second {
		t.Errorf("a stopped registration against a silent gateway took %s; the grace is %s", took.Round(time.Millisecond), registrationStopGrace)
	}
}

// BOUNDING: a registration that fails because of the stop has no lease to sign off.
func TestARegistrationCancelledByTheStopSignsNothingOff(t *testing.T) {
	signOffs := recordSignOffs(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := registerTunnelFn
	t.Cleanup(func() { registerTunnelFn = orig })
	registerTunnelFn = func(context.Context, string, string, string, string, []client.PortMapping, int, string, map[string]string, string, string, string) (*client.RegisterResponse, error) {
		cancel()
		return nil, context.Canceled
	}

	cfg := &config.ClientConfig{ServerURL: "https://edge.example", AuthToken: "t"}
	if _, failure := attemptRegistration(ctx, cfg, nil, "sub", nil); failure == nil || !failure.stopped {
		t.Fatalf("want a stopped failure, got %+v", failure)
	}
	if got := signOffs(); len(got) != 0 {
		t.Errorf("signed off a session that was never granted: %v", got)
	}
}

// main() itself cannot be driven by a unit test, so its wiring is pinned by source, as
// failover_audit_source_test.go does: each line below is one of the orderings #2721 depends on.
func TestMainWiresTheStopBeforeTheSignOff(t *testing.T) {
	body := funcSource(t, mainSource(t), "func main(")

	stop := strings.Index(body, "session.beginStop()")
	signOff := strings.Index(body, "deregisterSessionFn(serverURL, token)")
	if stop < 0 || signOff < 0 || stop > signOff {
		t.Error("the shutdown must stop the session loop (session.beginStop) BEFORE signing off; " +
			"otherwise a failover can commit a session the deregister never sees")
	}
	if strings.Contains(body, "regResp.SessionToken})") || strings.Contains(body, `strings.TrimRight(cfg.ServerURL, "/")+"/api/deregister"`) {
		t.Error("the shutdown reads cfg/regResp directly again: a data race with the session loop, and the wrong token at the new gateway")
	}
	if !strings.Contains(body, "context.WithCancel(tunnelCtx)") {
		t.Error("the session's context is no longer derived from tunnelCtx: a stop would close the live tunnel before the gateway is told")
	}
	if !strings.Contains(body, "StartTUIDashboard(tunnelCtx") {
		t.Error("the dashboard stops at the signal again: it freezes, and the shutdown's own messages are never shown")
	}
	if !strings.Contains(body, "<-shutdownDone") {
		t.Error("main no longer waits for the shutdown's sign-off: the process can exit with the deregister still in flight")
	}
	if n := strings.Count(body, "if !applySession(newResp, "); n != 4 {
		t.Errorf("%d of the 4 places a new session is applied leave the loop when the commit is refused", n)
	}
}

// A move to another gateway hands back the session it replaced, and releasing it signs that
// session off at the gateway it was on, with its own token -- not the new session (#2726).
func TestAMoveSignsOffTheSessionAtTheGatewayItLeft(t *testing.T) {
	signOffs := recordSignOffs(t)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newCurrentSession("https://us.example", "old", cancel)

	left, ok := s.commit("https://apac.example", "new")
	if !ok {
		t.Fatal("a commit before any stop was refused")
	}
	releaseLeftSession(left, "https://apac.example")

	got := signOffs()
	if len(got) != 1 || got[0] != (signedOff{"https://us.example", "old"}) {
		t.Fatalf("signed off %v, want only the old session at the gateway it left", got)
	}
}

// On the SAME gateway a sign-off would reach central as "this subdomain is gone from this
// node", which central applies to the new session too. A reconnect or an in-place re-register
// must leave the old session to the sweep (#2726).
func TestReRegisteringOnTheSameGatewaySignsNothingOff(t *testing.T) {
	signOffs := recordSignOffs(t)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newCurrentSession("https://us.example", "old", cancel)

	for _, newURL := range []string{"https://us.example", "https://US.example/", "https://us.example:443"} {
		left, ok := s.commit(newURL, "new")
		if !ok {
			t.Fatal("a commit before any stop was refused")
		}
		releaseLeftSession(left, newURL)
	}
	if got := signOffs(); len(got) != 0 {
		t.Fatalf("signed off %v on a same-gateway re-registration; that would take the new session down with it", got)
	}
}

// Nothing to release when there was no session before, or its token is unknown.
func TestReleasingNoSessionSignsNothingOff(t *testing.T) {
	signOffs := recordSignOffs(t)
	releaseLeftSession(sessionRef{}, "https://apac.example")
	releaseLeftSession(sessionRef{serverURL: "https://us.example"}, "https://apac.example")
	if got := signOffs(); len(got) != 0 {
		t.Fatalf("signed off %v with no session to release", got)
	}
}

// applySession must release the left session, and off the session loop: a sign-off can take
// deregisterTimeout against a gateway that has just failed, and the loop must not wait on it.
func TestApplySessionReleasesTheLeftSessionInTheBackground(t *testing.T) {
	src := funcSource(t, mainSource(t), "func main(")
	start := strings.Index(src, "applySession := func(")
	if start < 0 {
		t.Fatal("applySession not found in main()")
	}
	body := src[start:]
	body = body[:strings.Index(body, "\n\t}\n")]
	if !strings.Contains(body, "go releaseLeftSession(left, cfg.ServerURL)") {
		t.Fatal("applySession does not release the session it replaced in the background (#2726)")
	}
	if strings.Index(body, "go releaseLeftSession(") < strings.Index(body, "session.commit(") {
		t.Fatal("applySession releases a session before committing the new one")
	}
}
