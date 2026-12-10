package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"lfr-tunnel/pkg/config"
)

// newReservedViewServer starts a server through NewServer, so the reserved list reaches the
// registry the same way it does in production: from the config, at startup.
func newReservedViewServer(t *testing.T, reserved []string) *Server {
	t.Helper()
	cfg := &config.ServerConfig{
		Domains:                []string{"example.com"},
		DisableBackupScheduler: true,
		DBPath:                 filepath.Join(t.TempDir(), "reserved_view.db"),
		ReservedSubdomains:     reserved,
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}
	t.Cleanup(srv.Stop)
	return srv
}

// getReservedView goes through ServeHTTP, not the handler, so an unwired route fails here.
func getReservedView(t *testing.T, srv *Server, sessionToken string) (int, reservedSubdomainsView) {
	t.Helper()
	req := adminRequest(http.MethodGet, "http://example.com/api/admin/reserved-subdomains", nil, sessionToken)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	var view reservedSubdomainsView
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
			t.Fatalf("decoding %s: %v", w.Body.String(), err)
		}
	}
	return w.Code, view
}

func sourcesOf(view reservedSubdomainsView) map[string]string {
	out := map[string]string{}
	for _, e := range view.Names {
		out[e.Name] = e.Source
	}
	return out
}

// #2669: with no reserved_subdomains: key, every name is built-in and nothing is left out.
func TestAdminReservedSubdomainsShowsTheBuiltInList(t *testing.T) {
	srv := newReservedViewServer(t, nil)
	code, view := getReservedView(t, srv, newAdminSession(t, srv, "admin@example.com"))
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if view.Configured {
		t.Error("configured = true with no reserved_subdomains: key")
	}
	sources := sourcesOf(view)
	if len(sources) != len(defaultReservedSubdomains) {
		t.Errorf("got %d names, want the %d built-in ones: %v", len(sources), len(defaultReservedSubdomains), sources)
	}
	for name := range defaultReservedSubdomains {
		if sources[name] != reservedSourceBuiltIn {
			t.Errorf("%s: source = %q, want %q", name, sources[name], reservedSourceBuiltIn)
		}
	}
	if view.NotReservedDefaults == nil || len(view.NotReservedDefaults) != 0 {
		t.Errorf("not_reserved_defaults = %#v, want an empty list", view.NotReservedDefaults)
	}
}

// #2669: a configured list marks the names it added as config, keeps the built-in names it
// kept as built-in, and reports the built-in names it left out.
func TestAdminReservedSubdomainsShowsWhereEachNameComesFrom(t *testing.T) {
	var list []string
	for name := range defaultReservedSubdomains {
		if name != "www" && name != "blog" {
			list = append(list, name)
		}
	}
	list = append(list, "Agent-Notes")
	srv := newReservedViewServer(t, list)

	code, view := getReservedView(t, srv, newAdminSession(t, srv, "admin@example.com"))
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if !view.Configured {
		t.Error("configured = false with reserved_subdomains: set")
	}
	sources := sourcesOf(view)
	if sources["agent-notes"] != reservedSourceConfig {
		t.Errorf("agent-notes: source = %q, want %q (a name only the config adds)", sources["agent-notes"], reservedSourceConfig)
	}
	if sources["memory"] != reservedSourceBuiltIn {
		t.Errorf("memory: source = %q, want %q (a built-in name the config kept)", sources["memory"], reservedSourceBuiltIn)
	}
	if _, listed := sources["www"]; listed {
		t.Error("www is listed as reserved, but the configured list left it out")
	}
	if want := []string{"blog", "www"}; !reflect.DeepEqual(view.NotReservedDefaults, want) {
		t.Errorf("not_reserved_defaults = %v, want %v", view.NotReservedDefaults, want)
	}
	for i := 1; i < len(view.Names); i++ {
		if view.Names[i-1].Name >= view.Names[i].Name {
			t.Fatalf("names are not sorted: %v", view.Names)
		}
	}
}

// The view must match what the gateway enforces, not merely what the config says.
func TestAdminReservedSubdomainsMatchesTheEnforcedList(t *testing.T) {
	srv := newReservedViewServer(t, []string{"tunnel", "portal", "status", "extra"})
	code, view := getReservedView(t, srv, newAdminSession(t, srv, "admin@example.com"))
	// Without these two checks an empty view passes the loops below vacuously.
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(view.Names) != 4 || len(view.NotReservedDefaults) != len(defaultReservedSubdomains)-3 {
		t.Fatalf("got %d names and %d left-out defaults, want 4 and %d", len(view.Names), len(view.NotReservedDefaults), len(defaultReservedSubdomains)-3)
	}
	for _, e := range view.Names {
		if srv.registry.isValidSubdomain(e.Name) {
			t.Errorf("%s is listed as reserved but the registry would let a tunnel claim it", e.Name)
		}
	}
	for _, name := range view.NotReservedDefaults {
		if !srv.registry.isValidSubdomain(name) {
			t.Errorf("%s is listed as not reserved but the registry refuses it", name)
		}
	}
}

func TestAdminReservedSubdomainsIsAdminOnly(t *testing.T) {
	srv := newReservedViewServer(t, nil)
	if code, _ := getReservedView(t, srv, "not-a-session"); code == http.StatusOK || code == http.StatusNotFound {
		t.Errorf("status without an admin session = %d, want it refused (not 200, not 404)", code)
	}
}
