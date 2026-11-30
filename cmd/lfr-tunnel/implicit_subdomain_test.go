package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"lfr-tunnel/pkg/config"
)

// #2616: with no subdomain given, the client asks for the machine's name. A gateway that needs
// names reserved first refused it with a 403, and the tunnel never started.

// reserveFirstGateway accepts only the names in accepted, and refuses everything else exactly as
// the production gateway refuses an unreserved name. It records the names asked for, in order.
func reserveFirstGateway(t *testing.T, accepted ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/register" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the request: %v", err)
			return
		}
		var req struct {
			SubdomainPrefix string `json:"subdomain_prefix"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("decoding the request: %v", err)
			return
		}
		mu.Lock()
		asked = append(asked, req.SubdomainPrefix)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		for _, a := range accepted {
			if req.SubdomainPrefix == a {
				if _, err := w.Write([]byte(`{"status":"success","session_token":"tok","subdomain_prefix":"` + a + `"}`)); err != nil {
					t.Errorf("writing: %v", err)
				}
				return
			}
		}
		w.WriteHeader(http.StatusForbidden)
		body, err := json.Marshal(map[string]string{"status": "error", "error": reserveFirstRefusal})
		if err != nil {
			t.Errorf("encoding: %v", err)
			return
		}
		if _, err := w.Write(body); err != nil {
			t.Errorf("writing: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), asked...)
	}
}

// withReservations makes the gateway's reservation list answer names (or err), and sets the
// implicit (hostname) subdomain for the test.
func withReservations(t *testing.T, implicit string, names []string, err error) *int {
	t.Helper()
	oldList, oldImplicit := listReservedSubdomains, implicitSubdomain
	t.Cleanup(func() { listReservedSubdomains, implicitSubdomain = oldList, oldImplicit })
	calls := 0
	listReservedSubdomains = func(string, string) ([]string, error) {
		calls++
		return names, err
	}
	implicitSubdomain = implicit
	return &calls
}

// #2619: with exactly one reservation that is not the machine's name, it is used straight away --
// no refused attempt with the machine's name first.
func TestOneReservationIsUsedWithoutARefusedAttempt(t *testing.T) {
	srv, asked := reserveFirstGateway(t, "mine")
	withReservations(t, "liferay", []string{"mine"}, nil)

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	resp, sub, failure := registerWithReservedFallback(cfg, nil, "liferay", nil)
	if failure != nil {
		t.Fatalf("expected the reserved subdomain to register, got: %v\n%s", failure.err, adviceText(failure))
	}
	if sub != "mine" || resp.SubdomainPrefix != "mine" {
		t.Errorf("registered as %q (response %q), want the reserved 'mine'", sub, resp.SubdomainPrefix)
	}
	if got := strings.Join(asked(), ","); got != "mine" {
		t.Errorf("asked for %q, want only 'mine': the machine's name must not be tried and refused first", got)
	}
}

// The machine's name is kept whenever it is one of the user's reservations, however many they hold.
func TestMachineNameIsKeptWhenItIsReserved(t *testing.T) {
	srv, asked := reserveFirstGateway(t, "liferay")
	withReservations(t, "liferay", []string{"liferay", "mine"}, nil)

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	_, sub, failure := registerWithReservedFallback(cfg, nil, "liferay", nil)
	if failure != nil || sub != "liferay" {
		t.Fatalf("got sub %q, failure %v; want the machine's name", sub, failure)
	}
	if got := strings.Join(asked(), ","); got != "liferay" {
		t.Errorf("asked for %q, want only the machine's name", got)
	}
}

// A role that may auto-reserve, with no reservations yet: the machine's name is asked for and
// accepted, exactly as before #2616.
func TestNoReservationsStillTriesTheMachineName(t *testing.T) {
	srv, asked := reserveFirstGateway(t, "liferay")
	withReservations(t, "liferay", nil, nil)

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	if _, sub, failure := registerWithReservedFallback(cfg, nil, "liferay", nil); failure != nil || sub != "liferay" {
		t.Fatalf("got sub %q, failure %v; want the machine's name", sub, failure)
	}
	if len(asked()) != 1 {
		t.Errorf("%d registrations, want one", len(asked()))
	}
}

// The list could not be read: behave exactly as a client that never looked.
func TestUnreadableReservationsFallBackToTheMachineName(t *testing.T) {
	srv, _ := reserveFirstGateway(t, "liferay")
	withReservations(t, "liferay", nil, errors.New("gateway unreachable"))

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	if _, sub, failure := registerWithReservedFallback(cfg, nil, "liferay", nil); failure != nil || sub != "liferay" {
		t.Fatalf("got sub %q, failure %v; want the machine's name", sub, failure)
	}
}

// An explicit or configured subdomain is the user's choice: its refusal is reported, never
// replaced with another name.
func TestExplicitSubdomainIsNeverReplaced(t *testing.T) {
	srv, asked := reserveFirstGateway(t, "mine")
	calls := withReservations(t, "", []string{"mine"}, nil)

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t", Subdomain: "chosen"}
	_, sub, failure := registerWithReservedFallback(cfg, nil, "chosen", nil)
	if failure == nil {
		t.Fatal("an unreserved explicit subdomain must still be refused")
	}
	if sub != "chosen" || *calls != 0 || len(asked()) != 1 {
		t.Errorf("sub %q, reservations listed %d times, %d registrations; want the explicit name only", sub, *calls, len(asked()))
	}
}

func TestCustomDomainIsNeverReplaced(t *testing.T) {
	srv, _ := reserveFirstGateway(t, "mine")
	calls := withReservations(t, "liferay", []string{"mine"}, nil)

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t", CustomDomain: "demo.example.com"}
	if _, _, failure := registerWithReservedFallback(cfg, nil, "liferay", nil); failure == nil {
		t.Fatal("expected the refusal to stand for a custom-domain registration")
	}
	if *calls != 0 {
		t.Error("a custom-domain registration must not fall back to a reserved subdomain")
	}
}

// Only the reserve-first refusal gets the reservation advice. A quota, consent or token refusal is
// a different problem, and its own advice must stand.
func TestOtherRefusalsKeepTheirOwnAdvice(t *testing.T) {
	srv := registrationServer(t, http.StatusForbidden, `{"status":"error","error":"Subdomain reservation limit reached"}`, nil)
	withReservations(t, "liferay", nil, nil)

	cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
	_, _, failure := registerWithReservedFallback(cfg, nil, "liferay", nil)
	if failure == nil {
		t.Fatal("expected the refusal")
	}
	if strings.Contains(adviceText(failure), "No subdomain was given") {
		t.Errorf("a refusal other than reserve-first got the reservation advice:\n%s", adviceText(failure))
	}
}

func TestNoUsableReservationSaysWhatToDo(t *testing.T) {
	cases := []struct {
		name  string
		names []string
		err   error
		want  []string
	}{
		{"none", nil, nil, []string{"'liferay'", "no reserved subdomains", "-subdomain"}},
		{"several", []string{"alpha", "beta"}, nil, []string{"'liferay'", "alpha, beta", "-subdomain"}},
		{"unreadable", nil, errors.New("boom"), []string{"'liferay'", "could not be read", "-subdomain"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, asked := reserveFirstGateway(t)
			withReservations(t, "liferay", c.names, c.err)

			cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
			_, _, failure := registerWithReservedFallback(cfg, nil, "liferay", nil)
			if failure == nil {
				t.Fatal("expected a failure")
			}
			advice := adviceText(failure)
			for _, w := range c.want {
				if !strings.Contains(advice, w) {
					t.Errorf("advice does not mention %q:\n%s", w, advice)
				}
			}
			if len(asked()) != 1 {
				t.Errorf("%d registrations, want only the machine's name", len(asked()))
			}
		})
	}
}

func TestStartupSummaryNamesWhatIsAskedFor(t *testing.T) {
	if got := subdomainSummary("", "liferay"); !strings.HasPrefix(got, "liferay (this machine's name") {
		t.Errorf("implicit: %q", got)
	}
	if got := subdomainSummary("chosen", "liferay"); got != "chosen" {
		t.Errorf("configured: %q", got)
	}
	if strings.Contains(subdomainSummary("", "liferay"), "auto-assigned") {
		t.Error("the summary must not claim the name was assigned: the machine's name is asked for")
	}
}

func TestHostnameSubdomainIsUnchanged(t *testing.T) {
	cases := map[string]string{
		"liferay":              "liferay",
		"Peters-MacBook.local": "peters-macbook",
		"my_host name":         "my-host-name",
	}
	for host, want := range cases {
		if got := hostnameSubdomain(host, nil); got != want {
			t.Errorf("hostnameSubdomain(%q) = %q, want %q", host, got, want)
		}
	}
	if got := hostnameSubdomain("", errors.New("no hostname")); got != "se-dev" {
		t.Errorf("no hostname: %q, want se-dev", got)
	}
}

// A background tunnel that registered under the reserved subdomain is found by that name.
func TestPIDFileFollowsTheRegisteredName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	if err := writePID("liferay", 4242); err != nil {
		t.Fatal(err)
	}
	if err := renamePIDFileIfOwned("liferay", "mine", 4242); err != nil {
		t.Fatal(err)
	}
	if pid, err := readPID("mine"); err != nil || pid != 4242 {
		t.Errorf("readPID(mine) = %d, %v; want 4242", pid, err)
	}
	if _, err := readPID("liferay"); err == nil {
		t.Error("the pidfile under the machine's name should be gone")
	}
	// Not ours any more: left alone.
	if err := writePID("other", 1); err != nil {
		t.Fatal(err)
	}
	if err := renamePIDFileIfOwned("other", "mine2", 4242); err == nil {
		t.Error("a pidfile naming another process must not be moved")
	}
}
