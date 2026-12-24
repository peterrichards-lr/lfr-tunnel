package server

import (
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Guessing a tunnel's passcode or Basic Auth credentials used to be unlimited (#2759): every wrong
// answer was simply answered again, as fast as the caller could send. These bound it.
//
// They count FAILURES, keyed by visitor address AND tunnel host:
//   - not by address alone, or one visitor's typos would lock them out of every tunnel;
//   - not by host alone, or anyone could lock a tunnel's real users out by failing on purpose.
//
// Enforced by whichever gateway serves the host -- usually the edge holding the lease -- in its
// own memory, so an edge needs no database to do it. A guesser spread across gateways gets one
// allowance per gateway, and a restart (or an edge's nightly power-off) ends a lockout early.
// Both are acceptable for a measure whose job is to make guessing slow, not impossible.
const (
	authFailureLimit  = 10               // failures within authFailureWindow that start a lockout
	authFailureWindow = 15 * time.Minute // how long failures count towards the limit
	authLockout       = 15 * time.Minute // how long a lockout lasts
	// authFailureMaxKeys bounds the memory an address-spraying caller can make the tracker hold.
	authFailureMaxKeys    = 100_000
	authFailurePruneEvery = time.Minute
)

type authFailureKey struct {
	addr string // authFailureAddr of the visitor
	host string
}

type authFailureEntry struct {
	count       int
	windowStart time.Time // when the current run of failures began
	lockedUntil time.Time
	lastSeen    time.Time
}

// authFailureTracker is usable as its zero value, so a ProxyHandler built as a literal has one.
type authFailureTracker struct {
	mu        sync.Mutex
	now       func() time.Time // for tests; time.Now when nil
	entries   map[authFailureKey]*authFailureEntry
	lastPrune time.Time
}

// authFailureAddr is the address a failure is counted against. An IPv6 visitor is counted by its
// /64: one subscriber is routinely given a whole /64, so counting single addresses would hand a
// guesser an unlimited supply of fresh allowances.
func authFailureAddr(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is6() {
		if p, err := a.Prefix(64); err == nil {
			return p.String()
		}
	}
	return a.String()
}

func (t *authFailureTracker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// lockedOut reports whether key is locked out, and for how much longer.
func (t *authFailureTracker) lockedOut(key authFailureKey) (time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[key]
	if e == nil {
		return 0, false
	}
	if wait := e.lockedUntil.Sub(t.clock()); wait > 0 {
		return wait, true
	}
	return 0, false
}

// fail records one failed attempt and reports whether it started a lockout.
func (t *authFailureTracker) fail(key authFailureKey) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	t.pruneLocked(now)
	e := t.entries[key]
	if e == nil {
		if t.entries == nil {
			t.entries = make(map[authFailureKey]*authFailureEntry)
		}
		t.makeRoomLocked()
		e = &authFailureEntry{}
		t.entries[key] = e
	}
	e.lastSeen = now
	if e.count == 0 || now.Sub(e.windowStart) > authFailureWindow {
		e.count, e.windowStart = 0, now
	}
	e.count++
	if e.count < authFailureLimit {
		return false
	}
	e.count = 0
	e.lockedUntil = now.Add(authLockout)
	return true
}

// succeed clears key's failures. A lockout is never cleared this way: a caller that is locked out
// is refused before its credential is checked, so it cannot get here.
func (t *authFailureTracker) succeed(key authFailureKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.entries[key]; e != nil && !e.lockedUntil.After(t.clock()) {
		delete(t.entries, key)
	}
}

// pruneLocked drops entries that neither lock anyone out nor still count towards a lockout. It
// runs at most once a minute, from fail, so an idle gateway does no work and a busy one does a
// bounded amount.
func (t *authFailureTracker) pruneLocked(now time.Time) {
	if now.Sub(t.lastPrune) < authFailurePruneEvery {
		return
	}
	t.lastPrune = now
	for k, e := range t.entries {
		if !e.lockedUntil.After(now) && now.Sub(e.lastSeen) > authFailureWindow {
			delete(t.entries, k)
		}
	}
}

// makeRoomLocked evicts one entry when the tracker is full, preferring one that locks nobody out.
// Map order is random, so this looks at a handful rather than scanning a full map on every new
// key -- which, under the attack the cap exists for, would be every request.
func (t *authFailureTracker) makeRoomLocked() {
	if len(t.entries) < authFailureMaxKeys {
		return
	}
	now := t.clock()
	var victim *authFailureKey
	looked := 0
	for k, e := range t.entries {
		k := k
		if victim == nil {
			victim = &k
		}
		if !e.lockedUntil.After(now) {
			victim = &k
			break
		}
		if looked++; looked >= 16 {
			break
		}
	}
	if victim != nil {
		delete(t.entries, *victim)
	}
}

// authFailureKeyFor is the key a sign-in attempt on host is counted under.
func (p *ProxyHandler) authFailureKeyFor(r *http.Request, host string) authFailureKey {
	return authFailureKey{addr: authFailureAddr(p.clientIP(r)), host: strings.ToLower(host)}
}

// lockoutRetryAfter is wait rounded up to whole seconds, for a Retry-After header.
func lockoutRetryAfter(wait time.Duration) string {
	return strconv.Itoa(int(math.Ceil(wait.Seconds())))
}

// servePasscodeLockout answers a locked-out visitor with the passcode page, saying how long to
// wait, and 429 so a script sees a refusal rather than another chance.
func (p *ProxyHandler) servePasscodeLockout(w http.ResponseWriter, r *http.Request, host, redirectURI string, wait time.Duration) {
	minutes := int(math.Ceil(wait.Minutes()))
	unit := "minutes"
	if minutes == 1 {
		unit = "minute"
	}
	w.Header().Set("Retry-After", lockoutRetryAfter(wait))
	p.servePasscodePageStatus(w, r, host, redirectURI,
		fmt.Sprintf("Too many incorrect attempts. Please try again in %d %s.", minutes, unit),
		http.StatusTooManyRequests)
}

// logLockout records a lockout once, when it starts, so a guessing attempt is visible in the log.
func (p *ProxyHandler) logLockout(kind, host string, key authFailureKey) {
	slog.Warn(fmt.Sprintf("[Proxy] Locked out %s from %s sign-in on %s for %v after %d failed attempts",
		key.addr, kind, host, authLockout, authFailureLimit))
}

// checkBasicAuth enforces a tunnel's HTTP Basic Auth and reports whether the request may go on.
// A missing header is the browser's first request, before it has asked anyone, so only a wrong
// credential counts as a failed attempt (#2759).
func (p *ProxyHandler) checkBasicAuth(w http.ResponseWriter, r *http.Request, lease *TunnelLease, host string) bool {
	if lease.BasicAuth == "" {
		return true
	}
	challenge := func() {
		w.Header().Set("WWW-Authenticate", `Basic realm="Secure Liferay Tunnel"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	}
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" || !strings.HasPrefix(authHeader, "Basic ") {
		challenge()
		return false
	}
	key := p.authFailureKeyFor(r, host)
	if wait, locked := p.authFailures.lockedOut(key); locked {
		w.Header().Set("Retry-After", lockoutRetryAfter(wait))
		http.Error(w, "Too Many Requests - too many failed sign-in attempts", http.StatusTooManyRequests)
		return false
	}
	payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(authHeader, "Basic "))
	// Constant time, as VerifyPasscode is: a plain comparison returns sooner the earlier the
	// first wrong byte, which tells a guesser how much of its guess was right.
	if err != nil || subtle.ConstantTimeCompare(payload, []byte(lease.BasicAuth)) != 1 {
		if p.authFailures.fail(key) {
			p.logLockout("Basic Auth", host, key)
		}
		challenge()
		return false
	}
	p.authFailures.succeed(key)
	return true
}
