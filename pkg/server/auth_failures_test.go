package server

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeClock is a tracker clock the test moves by hand.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestTracker() (*authFailureTracker, *fakeClock) {
	c := &fakeClock{t: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	return &authFailureTracker{now: c.now}, c
}

var keyA = authFailureKey{addr: "198.51.100.9", host: "peters.lfr-demo.se"}

func failN(t *testing.T, tr *authFailureTracker, k authFailureKey, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if tr.fail(k) {
			t.Fatalf("failure %d of %d started a lockout; the limit is %d", i, n, authFailureLimit)
		}
	}
}

// The limit-th failure within the window starts a lockout, and one fewer does not (#2759).
func TestAuthFailures_LockOutAtTheLimit(t *testing.T) {
	tr, _ := newTestTracker()
	failN(t, tr, keyA, authFailureLimit-1)
	if _, locked := tr.lockedOut(keyA); locked {
		t.Fatal("locked out before the limit")
	}
	if !tr.fail(keyA) {
		t.Fatalf("failure %d did not start a lockout", authFailureLimit)
	}
	wait, locked := tr.lockedOut(keyA)
	if !locked || wait != authLockout {
		t.Fatalf("lockedOut = %v, %v; want %v, true", wait, locked, authLockout)
	}
}

func TestAuthFailures_LockoutEnds(t *testing.T) {
	tr, clock := newTestTracker()
	failN(t, tr, keyA, authFailureLimit-1)
	tr.fail(keyA)
	clock.advance(authLockout - time.Second)
	if _, locked := tr.lockedOut(keyA); !locked {
		t.Fatal("the lockout ended early")
	}
	clock.advance(2 * time.Second)
	if wait, locked := tr.lockedOut(keyA); locked {
		t.Fatalf("still locked out %v after the lockout ended", wait)
	}
}

// Failures older than the window stop counting: ten typos spread over a day are not a guesser.
func TestAuthFailures_OldFailuresStopCounting(t *testing.T) {
	tr, clock := newTestTracker()
	failN(t, tr, keyA, authFailureLimit-1)
	clock.advance(authFailureWindow + time.Second)
	failN(t, tr, keyA, authFailureLimit-1) // would be over the limit if the old run still counted
	if !tr.fail(keyA) {
		t.Fatal("a full run of failures inside a fresh window did not lock out")
	}
}

func TestAuthFailures_SuccessClearsTheCount(t *testing.T) {
	tr, _ := newTestTracker()
	failN(t, tr, keyA, authFailureLimit-1)
	tr.succeed(keyA)
	failN(t, tr, keyA, authFailureLimit-1)
}

// Another address, and the same address on another tunnel, are counted separately.
func TestAuthFailures_KeysAreIndependent(t *testing.T) {
	tr, _ := newTestTracker()
	failN(t, tr, keyA, authFailureLimit-1)
	tr.fail(keyA)
	for _, k := range []authFailureKey{
		{addr: "203.0.113.5", host: keyA.host},
		{addr: keyA.addr, host: "other.lfr-demo.se"},
	} {
		if _, locked := tr.lockedOut(k); locked {
			t.Errorf("%+v is locked out by another key's failures", k)
		}
	}
}

func TestAuthFailures_IPv6IsCountedByItsSlash64(t *testing.T) {
	a := authFailureAddr("2001:db8:1:2::1")
	b := authFailureAddr("2001:db8:1:2:ffff::9")
	c := authFailureAddr("2001:db8:1:3::1")
	if a != b {
		t.Errorf("two addresses in one /64 are counted apart: %q, %q", a, b)
	}
	if a == c {
		t.Errorf("addresses in different /64s are counted together: %q", a)
	}
	if got := authFailureAddr("::ffff:198.51.100.9"); got != "198.51.100.9" {
		t.Errorf("an IPv4-mapped address is counted as %q", got)
	}
	if got := authFailureAddr("198.51.100.9"); got != "198.51.100.9" {
		t.Errorf("an IPv4 address is counted as %q", got)
	}
}

// An address-spraying caller cannot grow the tracker past its cap.
func TestAuthFailures_HoldsNoMoreThanTheCap(t *testing.T) {
	tr, _ := newTestTracker()
	for i := 0; i < authFailureMaxKeys+50; i++ {
		tr.fail(authFailureKey{addr: fmt.Sprintf("k%d", i), host: "h"})
	}
	if n := len(tr.entries); n > authFailureMaxKeys {
		t.Fatalf("tracker holds %d keys, cap is %d", n, authFailureMaxKeys)
	}
}

// Entries that neither lock anyone out nor still count are dropped.
func TestAuthFailures_PrunesWhatNoLongerMatters(t *testing.T) {
	tr, clock := newTestTracker()
	tr.fail(keyA)
	clock.advance(authFailureWindow + authFailurePruneEvery + time.Second)
	tr.fail(authFailureKey{addr: "203.0.113.5", host: "h"}) // any failure runs the prune
	if _, ok := tr.entries[keyA]; ok {
		t.Fatal("a stale entry survived the prune")
	}
}

// The passcode form: the limit-th wrong passcode answers 429 and says to wait, and from then on
// even the right passcode is refused from that address -- but not from another (#2759).
func TestPasscode_GuessingIsLockedOut(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("passcode", HashPasscode(goodPasscode), "")

	for i := 1; i < authFailureLimit; i++ {
		if _, code := submitPasscode(p, lease, "wrong", unlistedIP); code != http.StatusUnauthorized {
			t.Fatalf("wrong passcode %d answered %d, want 401", i, code)
		}
	}
	if _, code := submitPasscode(p, lease, "wrong", unlistedIP); code != http.StatusTooManyRequests {
		t.Fatalf("wrong passcode %d answered %d, want 429", authFailureLimit, code)
	}
	cookie, code := submitPasscode(p, lease, goodPasscode, unlistedIP)
	if cookie != nil || code != http.StatusTooManyRequests {
		t.Fatalf("the right passcode during a lockout got cookie=%v code=%d; want refused with 429", cookie != nil, code)
	}
	if cookie, _ := submitPasscode(p, lease, goodPasscode, listedIP); cookie == nil {
		t.Fatal("another address was locked out by this one's guesses")
	}
}

func TestPasscode_LockoutPageSaysHowLongToWait(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("passcode", HashPasscode(goodPasscode), "")
	for i := 1; i < authFailureLimit; i++ {
		submitPasscode(p, lease, "wrong", unlistedIP)
	}
	r := httptest.NewRequest(http.MethodPost, "/lfr-tunnel-verify", strings.NewReader("passcode=wrong&redirect_uri=/"))
	r.Host = edgeHost
	r.RemoteAddr = unlistedIP + ":40000"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	p.checkAccessControls(w, r, lease, edgeHost)
	if got := w.Header().Get("Retry-After"); got != "900" {
		t.Errorf("Retry-After = %q, want 900", got)
	}
	if !strings.Contains(w.Body.String(), "Too many incorrect attempts. Please try again in 15 minutes.") {
		t.Errorf("the lockout page does not say how long to wait:\n%s", w.Body.String())
	}
}

func basicAuthRequest(fromIP, header string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = edgeHost
	r.RemoteAddr = fromIP + ":40002"
	if header != "" {
		r.Header.Set("Authorization", header)
	}
	return r
}

func basicHeader(cred string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(cred))
}

// Basic Auth: wrong credentials lock out, the right ones are then refused from that address
// only, and a request with no Authorization header -- the browser's first, before it has asked
// anyone -- never counts (#2759).
func TestBasicAuth_GuessingIsLockedOut(t *testing.T) {
	p := newEdgeProxy(t)
	lease := &TunnelLease{SubdomainPrefix: "peters", BasicAuth: "admin:right"}
	check := func(fromIP, header string) int {
		w := httptest.NewRecorder()
		if p.checkBasicAuth(w, basicAuthRequest(fromIP, header), lease, edgeHost) {
			return http.StatusOK
		}
		return w.Code
	}

	for i := 0; i < 3*authFailureLimit; i++ {
		if code := check(unlistedIP, ""); code != http.StatusUnauthorized {
			t.Fatalf("request %d with no Authorization header answered %d, want 401", i+1, code)
		}
	}
	if code := check(unlistedIP, basicHeader("admin:right")); code != http.StatusOK {
		t.Fatalf("the right credentials answered %d after unauthenticated requests: they were counted", code)
	}
	for i := 1; i <= authFailureLimit; i++ {
		if code := check(unlistedIP, basicHeader("admin:wrong")); code != http.StatusUnauthorized {
			t.Fatalf("wrong credentials %d answered %d, want 401", i, code)
		}
	}
	w := httptest.NewRecorder()
	if p.checkBasicAuth(w, basicAuthRequest(unlistedIP, basicHeader("admin:right")), lease, edgeHost) ||
		w.Code != http.StatusTooManyRequests {
		t.Fatalf("the right credentials during a lockout answered %d, want 429", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("a lockout answered without Retry-After")
	}
	if code := check(listedIP, basicHeader("admin:right")); code != http.StatusOK {
		t.Fatalf("another address answered %d: it was locked out by this one's guesses", code)
	}
}

// A tunnel without Basic Auth is not touched.
func TestBasicAuth_NotConfiguredPassesThrough(t *testing.T) {
	p := newEdgeProxy(t)
	if !p.checkBasicAuth(httptest.NewRecorder(), basicAuthRequest(unlistedIP, ""), &TunnelLease{}, edgeHost) {
		t.Fatal("a tunnel with no Basic Auth refused a request")
	}
}

// The window runs from the first failure of a run, not from the last: a failure every 14 minutes
// never reaches the limit, however long it goes on. Counted from the last failure instead, the
// window would never close and the count would only grow.
func TestAuthFailures_SlowSteadyFailuresNeverLockOut(t *testing.T) {
	tr, clock := newTestTracker()
	for i := 1; i <= 3*authFailureLimit; i++ {
		if tr.fail(keyA) {
			t.Fatalf("failure %d, each 14 minutes after the last, started a lockout", i)
		}
		clock.advance(14 * time.Minute)
	}
}

// The same address locked out on one tunnel can still sign in to another, through the form.
func TestPasscode_LockoutIsPerTunnel(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("passcode", HashPasscode(goodPasscode), "")
	for i := 0; i < authFailureLimit; i++ {
		submitPasscode(p, lease, "wrong", unlistedIP)
	}
	const otherHost = "carols.lfr-demo.se"
	other := &TunnelLease{SubdomainPrefix: "carols"}
	other.SetAccessControls(HashPasscode(goodPasscode), "", "passcode")
	r := httptest.NewRequest(http.MethodPost, "/lfr-tunnel-verify", strings.NewReader("passcode="+goodPasscode+"&redirect_uri=/"))
	r.Host = otherHost
	r.RemoteAddr = unlistedIP + ":40000"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	p.checkAccessControls(w, r, other, otherHost)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("the right passcode on another tunnel answered %d, want 303: the lockout is not per tunnel", w.Code)
	}
}
