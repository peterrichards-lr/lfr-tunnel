package server

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"
)

// fakeClock is a tracker clock the test moves by hand.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestTracker() (*authFailureTracker, *fakeClock) {
	c := &fakeClock{t: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	return &authFailureTracker{now: c.now}, c
}

var keyA = authFailureKey{addr: "198.51.100.9", host: "peters.lfr-demo.se", kind: authKindPasscode}

// wrong makes one wrong guess the way the handlers do -- begin, then failed -- and reports whether
// it was refused before being checked, and whether it started the lockout.
func wrong(tr *authFailureTracker, k authFailureKey, guess string) (refused, lockedNow bool) {
	_, ok, began := tr.begin(k, guess)
	if !ok {
		return true, began
	}
	return false, tr.failed(k)
}

// wrongN makes n distinct wrong guesses, none of which may lock out.
func wrongN(t *testing.T, tr *authFailureTracker, k authFailureKey, prefix string, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if refused, locked := wrong(tr, k, fmt.Sprintf("%s-%d", prefix, i)); refused || locked {
			t.Fatalf("distinct wrong guess %d of %d was refused=%v locked=%v; the limit is %d", i, n, refused, locked, authFailureLimit)
		}
	}
}

// The limit-th distinct wrong guess within the window starts a lockout, and one fewer does not.
func TestAuthFailures_LockOutAtTheLimit(t *testing.T) {
	tr, _ := newTestTracker()
	wrongN(t, tr, keyA, "g", authFailureLimit-1)
	if refused, locked := wrong(tr, keyA, "g-last"); refused || !locked {
		t.Fatalf("guess %d: refused=%v locked=%v; want checked, then locked", authFailureLimit, refused, locked)
	}
	wait, ok, _ := tr.begin(keyA, "the-right-one")
	if ok || wait != authLockout {
		t.Fatalf("begin during a lockout = %v, %v; want refused for %v", wait, ok, authLockout)
	}
}

func TestAuthFailures_LockoutEnds(t *testing.T) {
	tr, clock := newTestTracker()
	wrongN(t, tr, keyA, "g", authFailureLimit-1)
	wrong(tr, keyA, "g-last")
	clock.advance(authLockout - time.Second)
	if _, ok, _ := tr.begin(keyA, "x"); ok {
		t.Fatal("the lockout ended early")
	}
	clock.advance(2 * time.Second)
	if wait, ok, _ := tr.begin(keyA, "x"); !ok {
		t.Fatalf("still locked out %v after the lockout ended", wait)
	}
}

// Repeating a guess already counted costs nothing: a stale tab or script resending one old
// credential must not lock its owner out, and a repeat tells a guesser nothing new.
func TestAuthFailures_RepeatingAGuessCountsOnce(t *testing.T) {
	tr, _ := newTestTracker()
	for i := 0; i < 5*authFailureLimit; i++ {
		if refused, locked := wrong(tr, keyA, "the-old-password"); refused || locked {
			t.Fatalf("repeat %d of one wrong guess was refused=%v locked=%v", i+1, refused, locked)
		}
	}
	wrongN(t, tr, keyA, "new", authFailureLimit-2) // 1 + 8 distinct: still under the limit
}

// A burst of parallel guesses -- all begun before any has failed -- cannot exceed the limit: a
// guess is counted when it begins, not when it fails.
func TestAuthFailures_ParallelGuessesCannotExceedTheLimit(t *testing.T) {
	tr, _ := newTestTracker()
	checked := 0
	for i := 0; i < 1000; i++ {
		if _, ok, _ := tr.begin(keyA, fmt.Sprintf("burst-%d", i)); ok {
			checked++
		}
	}
	if checked != authFailureLimit {
		t.Fatalf("%d of 1000 in-flight guesses were let through to be checked; want %d", checked, authFailureLimit)
	}
}

// At the limit, with guesses still being checked, a repeat of one of them is not a new guess and
// must not start a lockout: it may be the right one, sent twice.
func TestAuthFailures_ARepeatAtTheLimitIsNotANewGuess(t *testing.T) {
	tr, _ := newTestTracker()
	for i := 0; i < authFailureLimit; i++ {
		tr.begin(keyA, fmt.Sprintf("inflight-%d", i))
	}
	if _, ok, locked := tr.begin(keyA, "inflight-0"); !ok || locked {
		t.Fatalf("a repeat of an in-flight guess at the limit was refused (locked=%v)", locked)
	}
}

// Guesses older than the window stop counting: ten typos spread over a day are not a guesser.
func TestAuthFailures_OldGuessesStopCounting(t *testing.T) {
	tr, clock := newTestTracker()
	wrongN(t, tr, keyA, "old", authFailureLimit-1)
	clock.advance(authFailureWindow + time.Second)
	wrongN(t, tr, keyA, "new", authFailureLimit-1) // over the limit if the old run still counted
}

// The window runs from the first guess of a run, not the last: a guess every 14 minutes never
// reaches the limit, however long it goes on.
func TestAuthFailures_SlowSteadyGuessesNeverLockOut(t *testing.T) {
	tr, clock := newTestTracker()
	for i := 1; i <= 3*authFailureLimit; i++ {
		if refused, locked := wrong(tr, keyA, fmt.Sprintf("slow-%d", i)); refused || locked {
			t.Fatalf("guess %d, each 14 minutes after the last, was refused=%v locked=%v", i, refused, locked)
		}
		clock.advance(14 * time.Minute)
	}
}

func TestAuthFailures_SuccessClearsTheCount(t *testing.T) {
	tr, _ := newTestTracker()
	wrongN(t, tr, keyA, "a", authFailureLimit-1)
	tr.succeed(keyA)
	wrongN(t, tr, keyA, "b", authFailureLimit-1)
}

// Another address, the same address on another tunnel, and the other credential on the same
// tunnel are all counted separately.
func TestAuthFailures_KeysAreIndependent(t *testing.T) {
	tr, _ := newTestTracker()
	wrongN(t, tr, keyA, "g", authFailureLimit-1)
	wrong(tr, keyA, "g-last")
	for _, k := range []authFailureKey{
		{addr: "203.0.113.5", host: keyA.host, kind: keyA.kind},
		{addr: keyA.addr, host: "other.lfr-demo.se", kind: keyA.kind},
		{addr: keyA.addr, host: keyA.host, kind: authKindBasicAuth},
	} {
		if _, ok, _ := tr.begin(k, "x"); !ok {
			t.Errorf("%+v is locked out by another key's guesses", k)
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
		tr.begin(authFailureKey{addr: fmt.Sprintf("k%d", i), host: "h", kind: authKindPasscode}, "x")
	}
	if n := len(tr.entries); n > authFailureMaxKeys {
		t.Fatalf("tracker holds %d keys, cap is %d", n, authFailureMaxKeys)
	}
}

// Entries that neither lock anyone out nor still count are dropped.
func TestAuthFailures_PrunesWhatNoLongerMatters(t *testing.T) {
	tr, clock := newTestTracker()
	wrong(tr, keyA, "x")
	clock.advance(authFailureWindow + authFailurePruneEvery + time.Second)
	tr.begin(authFailureKey{addr: "203.0.113.5", host: "h", kind: authKindPasscode}, "y") // runs the prune
	if _, ok := tr.entries[keyA]; ok {
		t.Fatal("a stale entry survived the prune")
	}
}

// Guesses are held as digests, never as the guess itself.
func TestAuthFailures_HoldsNoGuessInTheClear(t *testing.T) {
	tr, _ := newTestTracker()
	wrong(tr, keyA, "hunter2-plaintext")
	for d := range tr.entries[keyA].guesses {
		if strings.Contains(string(d[:]), "hunter2") {
			t.Fatal("a guess is held in the clear")
		}
	}
}

// The passcode form: the limit-th wrong passcode answers 429 and says to wait, and from then on
// even the right passcode is refused from that address -- but not from another (#2759).
func TestPasscode_GuessingIsLockedOut(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("passcode", HashPasscode(goodPasscode), "")

	for i := 1; i < authFailureLimit; i++ {
		if _, code := submitPasscode(p, lease, fmt.Sprintf("wrong-%d", i), unlistedIP); code != http.StatusUnauthorized {
			t.Fatalf("wrong passcode %d answered %d, want 401", i, code)
		}
	}
	if _, code := submitPasscode(p, lease, "wrong-last", unlistedIP); code != http.StatusTooManyRequests {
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

func lockOutPasscode(p *ProxyHandler, lease *TunnelLease, fromIP string) {
	for i := 0; i < authFailureLimit; i++ {
		submitPasscode(p, lease, fmt.Sprintf("wrong-%d", i), fromIP)
	}
}

func TestPasscode_LockoutPageSaysHowLongToWait(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("passcode", HashPasscode(goodPasscode), "")
	lockOutPasscode(p, lease, unlistedIP)
	r := httptest.NewRequest(http.MethodPost, "/lfr-tunnel-verify", strings.NewReader("passcode=again&redirect_uri=/"))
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

// The same address locked out on one tunnel can still sign in to another, through the form.
func TestPasscode_LockoutIsPerTunnel(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("passcode", HashPasscode(goodPasscode), "")
	lockOutPasscode(p, lease, unlistedIP)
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

// In production the gateway sees every request from nginx on loopback, and the visitor only in
// X-Real-IP. Visitors behind the same proxy must still be counted apart -- keyed on the peer
// address instead, one visitor's guesses would lock everybody out.
func TestPasscode_VisitorsBehindTheProxyAreCountedApart(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("passcode", HashPasscode(goodPasscode), "")
	submit := func(passcode, visitor string) int {
		form := "passcode=" + passcode + "&redirect_uri=/"
		r := httptest.NewRequest(http.MethodPost, "/lfr-tunnel-verify", strings.NewReader(form))
		r.Host = edgeHost
		r.RemoteAddr = "127.0.0.1:40000"
		r.Header.Set("X-Real-IP", visitor)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		p.checkAccessControls(w, r, lease, edgeHost)
		return w.Code
	}
	for i := 0; i < authFailureLimit; i++ {
		submit(fmt.Sprintf("wrong-%d", i), unlistedIP)
	}
	if code := submit("again", unlistedIP); code != http.StatusTooManyRequests {
		t.Fatalf("the guessing visitor answered %d, want 429: guesses were not counted against it", code)
	}
	if code := submit(goodPasscode, listedIP); code != http.StatusSeeOther {
		t.Fatalf("another visitor behind the same proxy answered %d, want 303: keyed on the proxy, not the visitor", code)
	}
}

// A tunnel with no passcode has nothing to guess, so POSTs to its verify path are not counted.
func TestPasscode_NoPasscodeIsNotCounted(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("whitelist", "", theWhitelist)
	for i := 0; i < 3*authFailureLimit; i++ {
		submitPasscode(p, lease, fmt.Sprintf("junk-%d", i), unlistedIP)
	}
	if n := len(p.authFailures.entries); n != 0 {
		t.Fatalf("POSTs to a tunnel with no passcode were counted: %d entries", n)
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
	// No success in between, which would clear a count: if the header-less requests had been
	// counted, the lockout would now come one wrong guess early.
	for i := 1; i <= authFailureLimit; i++ {
		if code := check(unlistedIP, basicHeader(fmt.Sprintf("admin:wrong-%d", i))); code != http.StatusUnauthorized {
			t.Fatalf("wrong credentials %d answered %d, want 401 (were the requests without credentials counted?)", i, code)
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

// A known passcode must not reset Basic Auth guessing on a tunnel that has both.
func TestBasicAuth_ACorrectPasscodeDoesNotResetIt(t *testing.T) {
	p := newEdgeProxy(t)
	lease := edgeLease("passcode", HashPasscode(goodPasscode), "")
	lease.BasicAuth = "admin:right"
	for i := 1; i < authFailureLimit; i++ {
		p.checkBasicAuth(httptest.NewRecorder(), basicAuthRequest(unlistedIP, basicHeader(fmt.Sprintf("admin:wrong-%d", i))), lease, edgeHost)
	}
	if cookie, _ := submitPasscode(p, lease, goodPasscode, unlistedIP); cookie == nil {
		t.Fatal("the correct passcode was refused")
	}
	w := httptest.NewRecorder()
	p.checkBasicAuth(w, basicAuthRequest(unlistedIP, basicHeader("admin:wrong-last")), lease, edgeHost)
	w = httptest.NewRecorder()
	if p.checkBasicAuth(w, basicAuthRequest(unlistedIP, basicHeader("admin:right")), lease, edgeHost) {
		t.Fatal("the Basic Auth count was reset by a correct passcode: the limit-th wrong guess did not lock out")
	}
}

// Through ServeHTTP, as a visitor reaches it: a Basic Auth tunnel locks out a guesser there too.
// Without this, deleting the call from ServeHTTP would leave every other test green.
func TestBasicAuth_EnforcedThroughServeHTTP(t *testing.T) {
	reg := newAccessTestRegistry(t)
	const host = "basic.lfr-demo.se"
	lease := leaseFor(reg, host, "basic")
	lease.BasicAuth = "admin:right"
	p := NewProxyHandler(reg, config.DefaultServerConfig())
	p.db = nil
	serve := func(header string) int {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
		r.Host = host
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("X-Real-IP", unlistedIP)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Code
	}
	if code := serve(""); code != http.StatusUnauthorized {
		t.Fatalf("no credentials answered %d, want 401", code)
	}
	for i := 0; i < authFailureLimit; i++ {
		serve(basicHeader(fmt.Sprintf("admin:wrong-%d", i)))
	}
	if code := serve(basicHeader("admin:right")); code != http.StatusTooManyRequests {
		t.Fatalf("the right credentials after %d wrong guesses answered %d through ServeHTTP, want 429", authFailureLimit, code)
	}
}

// A tunnel without Basic Auth is not touched.
func TestBasicAuth_NotConfiguredPassesThrough(t *testing.T) {
	p := newEdgeProxy(t)
	if !p.checkBasicAuth(httptest.NewRecorder(), basicAuthRequest(unlistedIP, ""), &TunnelLease{}, edgeHost) {
		t.Fatal("a tunnel with no Basic Auth refused a request")
	}
}
