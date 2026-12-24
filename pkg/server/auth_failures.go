package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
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
// They count DISTINCT WRONG GUESSES, keyed by visitor address, tunnel host and which credential:
//   - not by address alone, or one visitor's typos would lock them out of every tunnel;
//   - not by host alone, or anyone could lock a tunnel's real users out by failing on purpose;
//   - not passcode and Basic Auth together, or a known passcode would reset Basic Auth guessing;
//   - distinct guesses only, so a stale browser tab or script resending one old credential costs
//     one attempt, not a lockout. Repeating a guess tells a guesser nothing new.
//
// A guess is counted BEFORE it is checked, under the same lock as the lockout check, so a burst of
// parallel requests cannot all be checked before the first failure is recorded. Success clears it.
//
// The cost is shared addresses: everyone behind one NAT address, or one IPv6 /64, shares a count,
// so ten distinct wrong guesses from any of them lock all of them out of that tunnel's sign-in --
// and, since Basic Auth has no session, out of a Basic Auth tunnel entirely -- for the lockout.
//
// Enforced by the gateway holding the lease, in its own memory, so an edge needs no database to
// do it; a gateway without the lease forwards before access control. A restart, or an edge's
// nightly power-off, ends a lockout early. Acceptable for a measure whose job is to make guessing
// slow, not impossible.
const (
	authFailureLimit  = 10               // distinct wrong guesses within authFailureWindow that start a lockout
	authFailureWindow = 15 * time.Minute // how long guesses count, from the first of a run
	authLockout       = 15 * time.Minute // how long a lockout lasts
	// authFailureMaxKeys bounds the memory an address-spraying caller can make the tracker hold.
	authFailureMaxKeys    = 100_000
	authFailurePruneEvery = time.Minute
)

type authKind string

const (
	authKindPasscode  authKind = "passcode"
	authKindBasicAuth authKind = "Basic Auth"
)

type authFailureKey struct {
	addr string // authFailureAddr of the visitor
	host string
	kind authKind
}

// guessDigest names a guess without holding it: a keyed hash, truncated. The key is random per
// process, so the digests mean nothing outside it.
type guessDigest [16]byte

type authFailureEntry struct {
	guesses     map[guessDigest]struct{} // distinct guesses counted in the current window
	windowStart time.Time                // when the current run of guesses began
	lockedUntil time.Time
	lastSeen    time.Time
}

// authFailureTracker is usable as its zero value, so a ProxyHandler built as a literal has one.
type authFailureTracker struct {
	mu        sync.Mutex
	now       func() time.Time // for tests; time.Now when nil
	entries   map[authFailureKey]*authFailureEntry
	lastPrune time.Time
	digestKey []byte
}

// authFailureAddr is the address a guess is counted against. An IPv6 visitor is counted by its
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

func (t *authFailureTracker) digestLocked(guess string) guessDigest {
	if t.digestKey == nil {
		t.digestKey = make([]byte, 32)
		if _, err := rand.Read(t.digestKey); err != nil {
			// crypto/rand does not fail on supported platforms; a fixed key would only make the
			// digests guessable offline, and they never leave the process.
			slog.Warn("[Proxy] Could not seed the guess digest key", "error", err)
		}
	}
	m := hmac.New(sha256.New, t.digestKey)
	m.Write([]byte(guess))
	var d guessDigest
	copy(d[:], m.Sum(nil))
	return d
}

// begin is called before a credential is checked. It reports whether the check may go ahead; if
// not, how long the caller must wait, and whether this call is what started the lockout.
//
// A guess not yet counted in this window is counted now. One already counted is let through
// without counting again. A new guess beyond the limit starts the lockout and is refused.
func (t *authFailureTracker) begin(key authFailureKey, guess string) (wait time.Duration, ok, lockedNow bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	t.pruneLocked(now)
	e := t.entries[key]
	if e != nil {
		if w := e.lockedUntil.Sub(now); w > 0 {
			return w, false, false
		}
	} else {
		if t.entries == nil {
			t.entries = make(map[authFailureKey]*authFailureEntry)
		}
		t.makeRoomLocked(now)
		e = &authFailureEntry{}
		t.entries[key] = e
	}
	e.lastSeen = now
	if len(e.guesses) == 0 || now.Sub(e.windowStart) > authFailureWindow {
		e.guesses, e.windowStart = make(map[guessDigest]struct{}), now
	}
	d := t.digestLocked(guess)
	if _, seen := e.guesses[d]; seen {
		return 0, true, false
	}
	if len(e.guesses) >= authFailureLimit {
		e.lockedUntil, e.guesses = now.Add(authLockout), nil
		return authLockout, false, true
	}
	e.guesses[d] = struct{}{}
	return 0, true, false
}

// failed is called after a wrong guess that begin let through. It reports whether this failure
// reached the limit and so started the lockout.
func (t *authFailureTracker) failed(key authFailureKey) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	e := t.entries[key]
	if e == nil || e.lockedUntil.After(now) || len(e.guesses) < authFailureLimit {
		return false
	}
	e.lockedUntil, e.guesses = now.Add(authLockout), nil
	return true
}

// succeed clears key's count. A lockout is never cleared this way: begin refuses a locked-out
// caller before its credential is checked, so it cannot get here.
func (t *authFailureTracker) succeed(key authFailureKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.entries[key]; e != nil && !e.lockedUntil.After(t.clock()) {
		delete(t.entries, key)
	}
}

// pruneLocked drops entries that neither lock anyone out nor still count. It runs at most once a
// minute, on a sign-in attempt, so an idle gateway does no work and a busy one a bounded amount.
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
func (t *authFailureTracker) makeRoomLocked(now time.Time) {
	if len(t.entries) < authFailureMaxKeys {
		return
	}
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
func (p *ProxyHandler) authFailureKeyFor(r *http.Request, host string, kind authKind) authFailureKey {
	return authFailureKey{addr: authFailureAddr(p.clientIP(r)), host: strings.ToLower(host), kind: kind}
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
func (p *ProxyHandler) logLockout(host string, key authFailureKey) {
	slog.Warn(fmt.Sprintf("[Proxy] Locked out %s from %s sign-in on %s for %v after %d wrong guesses",
		key.addr, key.kind, host, authLockout, authFailureLimit))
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
	encoded := strings.TrimPrefix(authHeader, "Basic ")
	key := p.authFailureKeyFor(r, host, authKindBasicAuth)
	wait, ok, lockedNow := p.authFailures.begin(key, encoded)
	if !ok {
		if lockedNow {
			p.logLockout(host, key)
		}
		w.Header().Set("Retry-After", lockoutRetryAfter(wait))
		http.Error(w, "Too Many Requests - too many failed sign-in attempts", http.StatusTooManyRequests)
		return false
	}
	payload, err := base64.StdEncoding.DecodeString(encoded)
	// Constant time, as VerifyPasscode is: a plain comparison returns sooner the earlier the
	// first wrong byte, which tells a guesser how much of its guess was right.
	if err != nil || subtle.ConstantTimeCompare(payload, []byte(lease.BasicAuth)) != 1 {
		if p.authFailures.failed(key) {
			p.logLockout(host, key)
		}
		challenge()
		return false
	}
	p.authFailures.succeed(key)
	return true
}
