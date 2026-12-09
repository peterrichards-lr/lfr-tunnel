package server

import (
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"lfr-tunnel/pkg/config"
)

// The example config shows the built-in list as the starting point an operator copies. If the
// two drift, copying the example silently drops (or adds) reserved names.
func TestExampleConfigReservedSubdomainsMatchTheDefault(t *testing.T) {
	cfg, err := config.LoadServerConfig("../../resources/server/server-config.example.yaml")
	if err != nil {
		t.Fatalf("loading the example config: %v", err)
	}
	var want []string
	for name := range defaultReservedSubdomains {
		want = append(want, name)
	}
	got := append([]string(nil), cfg.ReservedSubdomains...)
	sort.Strings(want)
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("example reserved_subdomains = %v\nbuilt-in default         = %v", got, want)
	}
}

// #2667: a configured reserved_subdomains list replaces the built-in one.
func TestReservedSubdomainsFromConfigReplaceTheDefault(t *testing.T) {
	reg := NewRegistry(nil)
	dropped := reg.SetReservedSubdomains([]string{" Tunnel ", "portal", "status", "Agent-Notes"})

	if reg.isValidSubdomain("agent-notes") {
		t.Error("a configured name must be refused as reserved")
	}
	if reg.isValidSubdomain("TUNNEL") {
		t.Error("configured names must match in any case, after trimming")
	}
	if !reg.isValidSubdomain("www") {
		t.Error("a default name left out of the configured list must no longer be reserved")
	}
	if ok, reason := reg.CheckSubdomain("agent-notes", []string{"example.com"}); ok || reason != "reserved subdomain name" {
		t.Errorf("CheckSubdomain(agent-notes) = %v, %q; want refused as reserved", ok, reason)
	}
	if _, _, err := reg.Register("u1", "agent-notes", []PortMapping{{LocalPort: 3000}}, []string{"example.com"}, 100, "127.0.0.1", "", nil); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("Register(agent-notes) err = %v; want refused as reserved", err)
	}

	// Every default except the three kept, sorted, so the startup warning names them.
	want := []string{"admin", "api", "assets", "auth", "billing", "blog", "dev", "git", "mail", "memory", "prod", "root", "static", "test", "www"}
	if !reflect.DeepEqual(dropped, want) {
		t.Errorf("dropped defaults = %v, want %v", dropped, want)
	}
}

// Absent (nil) gives the built-in list; an explicit empty list reserves nothing.
func TestReservedSubdomainsAbsentVersusEmpty(t *testing.T) {
	reg := NewRegistry(nil)
	for name := range defaultReservedSubdomains {
		if reg.isValidSubdomain(name) {
			t.Errorf("a new registry must reserve the default name %q", name)
		}
	}

	reg.SetReservedSubdomains([]string{})
	if !reg.isValidSubdomain("tunnel") {
		t.Error("an explicit empty list must reserve nothing")
	}
	if got := reg.ReservedSubdomains(); got == nil || len(got) != 0 {
		t.Errorf("an empty set must list as an empty, non-nil slice so it travels as a list, got %#v", got)
	}

	if dropped := reg.SetReservedSubdomains(nil); dropped != nil {
		t.Errorf("restoring the default must report nothing dropped, got %v", dropped)
	}
	if reg.isValidSubdomain("memory") {
		t.Error("restoring the default must reserve memory again")
	}
}

// A configured list that keeps every default reports nothing dropped, so no warning is logged.
func TestReservedSubdomainsSupersetDropsNothing(t *testing.T) {
	list := []string{"extra"}
	for name := range defaultReservedSubdomains {
		list = append(list, name)
	}
	reg := NewRegistry(nil)
	if dropped := reg.SetReservedSubdomains(list); len(dropped) != 0 {
		t.Errorf("a superset of the defaults must drop nothing, got %v", dropped)
	}
	if reg.isValidSubdomain("extra") {
		t.Error("the added name must be reserved")
	}
}

// #2667: central is the source of truth. An edge configured with nothing starts on the
// built-in default and, once it connects, enforces central's configured list instead.
func TestEdgeTakesReservedSubdomainsFromCentral(t *testing.T) {
	const usToken = "edge-us-secretvalue"

	cfgCentral := config.DefaultServerConfig()
	cfgCentral.DBPath = filepath.Join(t.TempDir(), "control.db")
	cfgCentral.Domains = []string{"lfr-demo.se"}
	cfgCentral.DisableBackupScheduler = true
	cfgCentral.EdgeNodes = []config.EdgeNodeConfig{
		{ID: "edge-us", TokenHash: hashOf(usToken), URL: "https://us.lfr-demo.se"},
	}
	// Keeps the defaults minus www, plus a name only central knows about.
	var list []string
	for name := range defaultReservedSubdomains {
		if name != "www" {
			list = append(list, name)
		}
	}
	cfgCentral.ReservedSubdomains = append(list, "central-only")
	central, ts := startCentralForNodeSet(t, cfgCentral)

	edge := nodeSetTestEdge(t, ts.URL, usToken, "us.lfr-demo.se")
	defer edge.Stop()

	waitUntil(t, stated("the edge to enforce central's reserved list"), func() bool {
		return !edge.registry.isValidSubdomain("central-only")
	})
	if !edge.registry.isValidSubdomain("www") {
		t.Error("the edge still reserves www, which central's list dropped -- it is not using central's list")
	}
	if got, want := edge.registry.ReservedSubdomains(), central.registry.ReservedSubdomains(); !reflect.DeepEqual(got, want) {
		t.Errorf("edge list = %v\ncentral list = %v", got, want)
	}
}

// Before the first handshake, and when central sends nothing, an edge keeps the fallback.
func TestEdgeWithoutCentralKeepsTheDefault(t *testing.T) {
	edge := nodeSetTestEdge(t, "http://127.0.0.1:1", "unused-token-value", "us.lfr-demo.se")
	defer edge.Stop()
	if edge.registry.isValidSubdomain("memory") || edge.registry.isValidSubdomain("tunnel") {
		t.Error("an edge that has heard nothing from central must enforce the built-in default")
	}
}
