package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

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

	if s.commit("https://b.example", "t1") {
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

	if !s.commit("https://b.example", "t1") || !s.commit("https://c.example", "t2") {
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
				ok := s.commit(fmt.Sprintf("gw-%d", i), fmt.Sprintf("tok-%d", i))
				accepted = append(accepted, ok)
				if i == releaseAt {
					close(release)
				}
				if !ok && i > releaseAt {
					// Two more after the first refusal: a stop is not undone.
					for k := 1; k <= 2; k++ {
						accepted = append(accepted, s.commit(fmt.Sprintf("gw-%d", i+k), fmt.Sprintf("tok-%d", i+k)))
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
	if !strings.Contains(body, "<-shutdownDone") {
		t.Error("main no longer waits for the shutdown's sign-off: the process can exit with the deregister still in flight")
	}
	if n := strings.Count(body, "if !applySession(newResp, "); n != 4 {
		t.Errorf("%d of the 4 places a new session is applied leave the loop when the commit is refused", n)
	}
}
