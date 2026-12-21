package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"lfr-tunnel/pkg/config"
	"lfr-tunnel/pkg/regionvocab"
)

// An edge advertised the control plane at "tunnel." + its OWN first domain (#2711).
//
// Live on 2026-12-21, in.lfr-demo.se answered /api/version with
//
//	{"central": "https://tunnel.aws-edge-in.lfr-demo.se", "eu": "https://tunnel.aws-edge-in.lfr-demo.se"}
//
// while central advertised itself as https://tunnel.lfr-demo.se. The edge's name is two labels under
// the zone, outside the *.lfr-demo.se certificate, so a client that fetched its region list from an
// edge and elected 'eu' failed TLS on every attempt. The fixture is edge-in's domain list in the
// order that produced it: the retired aws-edge-* name first.

// regionsFrom fetches /api/version through the router, so the test covers what a client receives
// rather than a helper that the handler might stop calling.
func regionsFrom(t *testing.T, cfg *config.ServerConfig, host string) map[string]string {
	t.Helper()
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("creating the server: %v", err)
	}
	t.Cleanup(srv.Stop)

	req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.Host = host
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/version on %s: got %d, want 200", host, rec.Code)
	}
	var resp struct {
		Regions map[string]string `json:"regions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding /api/version: %v", err)
	}
	return resp.Regions
}

func edgeInConfig(controlPlaneURL string) *config.ServerConfig {
	cfg := config.DefaultServerConfig()
	cfg.Domains = []string{"aws-edge-in.lfr-demo.se", "in.lfr-demo.se", "lfr-demo.se"}
	cfg.TunnelDomains = []string{"lfr-demo.se"}
	cfg.ControlPlaneURL = controlPlaneURL
	return cfg
}

func TestEdgeAdvertisesTheControlPlaneUnderTheCentralAliases(t *testing.T) {
	regions := regionsFrom(t, edgeInConfig("https://tunnel.lfr-demo.se"), "in.lfr-demo.se")

	aliases := regionvocab.SortedCentralAliases()
	if len(aliases) == 0 {
		t.Fatal("no central aliases declared, so nothing below would be checked")
	}
	for _, alias := range aliases {
		got, ok := regions[alias]
		if !ok {
			t.Errorf("region %q missing from the edge's list: %#v", alias, regions)
			continue
		}
		if got != "https://tunnel.lfr-demo.se" {
			t.Errorf("region %q: got %q, want the control plane https://tunnel.lfr-demo.se", alias, got)
		}
	}
}

// The value is copied into the region map, and the client appends paths to it.
func TestEdgeCentralAliasTrimsControlPlaneTrailingSlash(t *testing.T) {
	regions := regionsFrom(t, edgeInConfig("https://tunnel.lfr-demo.se/"), "in.lfr-demo.se")
	if got := regions["central"]; got != "https://tunnel.lfr-demo.se" {
		t.Errorf("central: got %q, want https://tunnel.lfr-demo.se", got)
	}
}

// The gateway's own pages for a tunnel host carry <base href> at the portal. For a custom domain
// -- a host outside every configured domain -- an edge fell back to "tunnel." + its first domain,
// the same unreachable name.
func TestEdgeProxyBaseForCustomDomainIsTheControlPlane(t *testing.T) {
	p := &ProxyHandler{config: edgeInConfig("https://tunnel.lfr-demo.se/")}
	req := httptest.NewRequest(http.MethodGet, "https://demo.customer.example/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")

	if got := p.getPortalBaseURL(req, "demo.customer.example"); got != "https://tunnel.lfr-demo.se" {
		t.Errorf("custom-domain base on an edge: got %q, want the control plane", got)
	}
}

// BOUNDING: a tunnel on a configured domain keeps the request's own tunnel.<domain>; only the
// custom-domain fallback moved. The control plane is given a name unlike tunnel.<domain> so the
// two branches cannot produce the same string.
func TestEdgeProxyBaseForSharedDomainIsUnchanged(t *testing.T) {
	p := &ProxyHandler{config: edgeInConfig("https://cp.lfr-demo.se")}
	req := httptest.NewRequest(http.MethodGet, "https://peter.lfr-demo.se/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := p.getPortalBaseURL(req, "peter.lfr-demo.se"); got != "https://tunnel.lfr-demo.se" {
		t.Errorf("shared-domain base on an edge: got %q, want https://tunnel.lfr-demo.se", got)
	}
}

// The proxy fallback honours central_url first, like the region map: on the e2e edge,
// control_plane_url is an internal address a browser cannot reach.
func TestEdgeProxyBaseForCustomDomainPrefersCentralURL(t *testing.T) {
	cfg := edgeInConfig("http://lfr-tunneld-control:8080")
	cfg.CentralURL = "https://tunnel.lfr-demo.se"
	p := &ProxyHandler{config: cfg}
	req := httptest.NewRequest(http.MethodGet, "https://demo.customer.example/", nil)
	if got := p.getPortalBaseURL(req, "demo.customer.example"); got != "https://tunnel.lfr-demo.se" {
		t.Errorf("custom-domain base with central_url on an edge: got %q, want central_url", got)
	}
}

// An explicit central_url still wins on an edge, as it does on central (#1286).
func TestEdgeCentralURLStillOverridesControlPlaneURL(t *testing.T) {
	cfg := edgeInConfig("http://lfr-tunneld-control:8080")
	cfg.CentralURL = "https://gateway.lfr-demo.se"
	regions := regionsFrom(t, cfg, "in.lfr-demo.se")
	if got := regions["central"]; got != "https://gateway.lfr-demo.se" {
		t.Errorf("central: got %q, want the configured central_url", got)
	}
}
