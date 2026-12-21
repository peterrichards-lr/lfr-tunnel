package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
)

// currentSession is the one record of which gateway session this client holds (#2721).
//
// Two goroutines need it. The session loop replaces it on every failover, failback, move and
// reconnect; the shutdown signs it off. Before this, the shutdown read cfg.ServerURL and
// regResp.SessionToken directly while the loop wrote both -- a data race, and one that could
// send the old token to the new gateway. And because the shutdown only cancelled the loop AFTER
// its deregister, a failover finishing inside that window committed a session the shutdown had
// never seen, and its lease stayed on the gateway until the orphan sweep: precisely the
// "already taken" 409 on an immediate restart that the deregister exists to prevent.
//
// commit and beginStop share one lock, so each new session is signed off exactly once: either it
// was committed before the stop and beginStop returns it, or it arrived after and commit refuses
// it and signs it off itself. There is no third ordering.
type currentSession struct {
	mu        sync.Mutex
	stopping  bool
	serverURL string
	token     string
	// stop cancels the session loop's context. Called under mu, so that once beginStop returns
	// no commit can succeed and nothing new can begin.
	stop context.CancelFunc
}

func newCurrentSession(serverURL, token string, stop context.CancelFunc) *currentSession {
	return &currentSession{serverURL: serverURL, token: token, stop: stop}
}

// sessionRef names one gateway session: where it is, and the token that signs it off.
type sessionRef struct{ serverURL, token string }

// commit records a session the gateway has just granted, and returns the one it replaced. ok is
// false once a stop has begun: the caller must not use the session, and commit has already
// signed it off.
func (s *currentSession) commit(serverURL, token string) (replaced sessionRef, ok bool) {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		// Outside the lock: a deregister can take deregisterTimeout, and nothing else is waiting
		// on this session -- the shutdown has its own.
		deregisterSessionFn(serverURL, token)
		return sessionRef{}, false
	}
	replaced = sessionRef{s.serverURL, s.token}
	s.serverURL, s.token = serverURL, token
	s.mu.Unlock()
	return replaced, true
}

// releaseLeftSession signs off the session a move left behind, so the gateway it left drops the
// lease now instead of at its orphan sweep (#2726). Best effort, and run off the session loop.
//
// Only when the new session is on a DIFFERENT gateway. A sign-off runs the gateway's lease
// cleanup, and that tells central the subdomain is gone from that node -- central drops the
// node's leases for the subdomain by (subdomain, node), so on the SAME gateway that would take
// the new session with it. A reconnect, or re-registering in place after the lease was lost,
// is therefore left to the sweep exactly as before. Across gateways each step is already scoped
// to the gateway that runs it (#1147 routing, partitionEdgeLeasesForDeregister, the DNS
// publisher's generation check); the sweep runs the same cleanup after every move, only later.
func releaseLeftSession(left sessionRef, newServerURL string) {
	if left.token == "" || left.serverURL == "" {
		return
	}
	if gatewayHostKey(left.serverURL) == gatewayHostKey(newServerURL) {
		return
	}
	deregisterSessionFn(left.serverURL, left.token)
}

// beginStop marks the client stopping, cancels the session loop, and returns the session to sign
// off. Only the first call returns first=true; a second stop signal is the user forcing the quit.
func (s *currentSession) beginStop() (serverURL, token string, first bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	first = !s.stopping
	s.stopping = true
	if s.stop != nil {
		s.stop()
	}
	return s.serverURL, s.token, first
}

// deregisterSessionFn is a seam so tests can see which sessions were signed off, and where.
var deregisterSessionFn = deregisterSession

// deregisterSession tells the gateway the session is over, so it drops the lease now rather than
// at its orphan sweep. Best-effort and bounded by deregisterTimeout: an unreachable gateway must
// not hold up the exit.
func deregisterSession(serverURL, token string) {
	if serverURL == "" || token == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), deregisterTimeout)
	defer cancel()
	body, err := json.Marshal(map[string]string{"session_token": token})
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(serverURL, "/")+"/api/deregister", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	if cerr := resp.Body.Close(); cerr != nil {
		slog.Debug("closing the deregister response", "err", cerr)
	}
}
