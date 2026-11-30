package client

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestListReservedSubdomainsReturnsLiveNamesOnly(t *testing.T) {
	old := reservationsNow
	t.Cleanup(func() { reservationsNow = old })
	reservationsNow = func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) }

	var sawAuth, sawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth, sawQuery = r.Header.Get("Authorization"), r.URL.RawQuery
		if r.URL.Path != "/api/portal/reservations" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if _, err := w.Write([]byte(`{"reservations":[
			{"subdomain":"beta","domain":"lfr-demo.se"},
			{"subdomain":"Alpha","domain":"lfr-demo.se","expires_at":"2027-01-01T00:00:00Z"},
			{"subdomain":"alpha","domain":"other.example"},
			{"subdomain":"","domain":"demo.customer.com"},
			{"subdomain":"gone","domain":"lfr-demo.se","expires_at":"2026-11-01T00:00:00Z"}
		],"limit":3,"used":3}`)); err != nil {
			t.Errorf("writing: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	names, err := ListReservedSubdomains(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names, ","); got != "alpha,beta" {
		t.Errorf("got %q, want alpha,beta: live subdomains, once each, no custom domain, no expired one", got)
	}
	if sawAuth != "Bearer secret" || strings.Contains(sawQuery, "secret") {
		t.Errorf("the token must go in the Authorization header only (header %q, query %q)", sawAuth, sawQuery)
	}
}

// A regional edge holds no reservations and answers 421 naming the control plane.
func TestListReservedSubdomainsFollowsAnEdgeToTheControlPlane(t *testing.T) {
	central := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write([]byte(`{"reservations":[{"subdomain":"mine","domain":"lfr-demo.se"}]}`)); err != nil {
			t.Errorf("writing: %v", err)
		}
	}))
	t.Cleanup(central.Close)
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMisdirectedRequest)
		if _, err := w.Write([]byte(`{"error":"this gateway is a regional edge","control_plane":"` + central.URL + `"}`)); err != nil {
			t.Errorf("writing: %v", err)
		}
	}))
	t.Cleanup(edge.Close)

	names, err := ListReservedSubdomains(edge.URL, "t")
	if err != nil || len(names) != 1 || names[0] != "mine" {
		t.Fatalf("got %v, %v; want [mine] from the control plane", names, err)
	}
}

func TestListReservedSubdomainsReportsARefusedToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	if _, err := ListReservedSubdomains(srv.URL, "t"); !errors.Is(err, ErrTokenRefused) {
		t.Errorf("got %v, want ErrTokenRefused", err)
	}
}
