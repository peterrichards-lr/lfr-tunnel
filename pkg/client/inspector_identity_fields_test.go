package client

import (
	"encoding/json"
	"testing"
)

// TestInspectorServesTheFieldsLDMUsesToIdentifyATunnel pins the Inspector JSON that Liferay Docker
// Manager reads to decide whether a local Inspector belongs to a project's own tunnel (#2635).
//
// LDM shares several projects from one machine, and they share the default Inspector port. Before
// LDM 2.27.0-pre.7 it read keys this client never sends, so a project whose share had been refused
// reported another project's tunnel as its own. Its fix matches on the keys below. They are a
// contract with an external consumer: renaming one breaks `ldm share status` with every test here
// still green, unless this test fails first. Change them deliberately, and tell LDM.
//
// Served through the real StartInspector rather than a copied handler -- TestInspectorHealthzAndInfo
// rebuilds /api/info by hand, so it cannot notice a rename in inspector.go.
func TestInspectorServesTheFieldsLDMUsesToIdentifyATunnel(t *testing.T) {
	const (
		sub      = "e2e-boot"
		destPort = 8080
	)
	engine := NewInterceptorEngine("127.0.0.1", nil)
	engine.ClientSubdomain = sub // what cmd/lfr-tunnel sets from -subdomain at startup
	engine.DestPort = destPort
	engine.SetSubdomainDetails(sub, sub, true, false)

	port := startInspectorForTest(t, engine, 56331)

	// Decoded into maps, not structs: a struct would read a missing key as its zero value, and
	// "the key is gone" is exactly the failure this guards.
	_, body := getInspector(t, port, "/api/info")
	var info map[string]any
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decoding /api/info: %v\n%s", err, body)
	}
	if got, ok := info["client_subdomain"]; !ok || got != sub {
		t.Errorf("/api/info client_subdomain = %v (present: %v), want %q -- LDM's primary key for "+
			"\"is this inspector my project's tunnel\"", got, ok, sub)
	}
	subdomain, _ := info["subdomain"].(map[string]any)
	if got, ok := subdomain["assigned"]; !ok || got != sub {
		t.Errorf("/api/info subdomain.assigned = %v (present: %v), want %q", got, ok, sub)
	}
	destination, _ := info["destination"].(map[string]any)
	if got, ok := destination["port"].(float64); !ok || int(got) != destPort {
		t.Errorf("/api/info destination.port = %v (present: %v), want %d -- two projects cannot "+
			"share a host port, so LDM can match on it", destination["port"], ok, destPort)
	}

	_, body = getInspector(t, port, "/api/state")
	var state map[string]any
	if err := json.Unmarshal(body, &state); err != nil {
		t.Fatalf("decoding /api/state: %v\n%s", err, body)
	}
	if got, ok := state["assigned"]; !ok || got != sub {
		t.Errorf("/api/state assigned = %v (present: %v), want %q", got, ok, sub)
	}
}
