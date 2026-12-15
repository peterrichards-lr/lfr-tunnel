package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"
	"lfr-tunnel/pkg/db"
)

// TestScanRequestBodies_ReachesAnEdgeLease is #2691's edge-sync requirement: an edge has no
// database, so the WAF body opt-in only reaches a tunnel it serves by riding the control channel.
// Switching it OFF must arrive too. The message drops a false field (omitempty), which is only
// safe because the edge replaces the whole policy, so that direction is asserted after the opt-in
// has been seen to arrive -- a frame that never crossed the wire cannot pass it.
func TestScanRequestBodies_ReachesAnEdgeLease(t *testing.T) {
	cfgControl := config.DefaultServerConfig()
	cfgControl.DBPath = filepath.Join(t.TempDir(), "control.db")
	cfgControl.Domains = []string{"example.se"}
	cfgControl.DisableBackupScheduler = true
	edgeToken := "usedge-mysecrettokenvalue"
	sum := sha256.Sum256([]byte(edgeToken))
	cfgControl.EdgeNodes = []config.EdgeNodeConfig{{ID: "usedge", TokenHash: hex.EncodeToString(sum[:])}}

	controlSrv, err := NewServer(cfgControl)
	if err != nil {
		t.Fatal(err)
	}
	defer controlSrv.Stop()
	ts := httptest.NewServer(controlSrv)
	defer ts.Close()

	cfgEdge := config.DefaultServerConfig()
	cfgEdge.DBPath = ""
	cfgEdge.Domains = []string{"usedge.example.se"}
	cfgEdge.ControlPlaneURL = ts.URL
	cfgEdge.EdgeToken = edgeToken
	cfgEdge.DisableBackupScheduler = true
	edgeSrv, err := NewServer(cfgEdge)
	if err != nil {
		t.Fatal(err)
	}
	defer edgeSrv.Stop()

	waitUntil(t, stated("the edge to connect its control channel"), func() bool {
		controlSrv.edgeClientsMu.RLock()
		defer controlSrv.edgeClientsMu.RUnlock()
		return controlSrv.edgeClients["usedge"] != nil
	})

	const sub = "scan-edge"
	if _, _, err := edgeSrv.registry.Register("user-1", sub, []PortMapping{{LocalPort: 8080}}, []string{"usedge.example.se"}, 100, "127.0.0.1", "", nil); err != nil {
		t.Fatal(err)
	}
	lease, ok := edgeSrv.registry.GetLease(sub + ".usedge.example.se")
	if !ok {
		t.Fatal("the edge lease was not registered")
	}
	if lease.ScansRequestBodies() {
		t.Fatal("a new edge lease must not scan request bodies")
	}

	controlSrv.BroadcastAccessControlUpdate(sub, accessControls{AccessMode: "or", ScanRequestBodies: true})
	waitUntil(t, stated("the opt-in to reach the edge lease"), lease.ScansRequestBodies)

	controlSrv.BroadcastAccessControlUpdate(sub, accessControls{AccessMode: "or"})
	waitUntil(t, stated("switching the opt-in off to reach the edge lease"), func() bool { return !lease.ScansRequestBodies() })
}

// TestScanRequestBodies_PortalEditAndPartialSaves covers the portal endpoint: opting in is stored
// and reaches a live lease at once, a save that does not mention the field -- what the client
// Inspector and the V1 portal send -- leaves it as it is, and an explicit false turns it off.
func TestScanRequestBodies_PortalEditAndPartialSaves(t *testing.T) {
	srv := setupTestServerForAPI(t)
	defer srv.Stop()

	dev := &db.User{ID: "dev-scan@example.com", Email: "dev-scan@example.com", Role: "developer", Status: "approved"}
	if err := srv.db.CreateUser(dev); err != nil {
		t.Fatal(err)
	}
	if err := srv.db.CreateSubdomainReservation(&db.SubdomainReservation{UserID: dev.ID, Subdomain: "scan-api", Domain: "example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := srv.registry.Register(dev.ID, "scan-api", []PortMapping{{LocalPort: 8080}}, []string{"example.com"}, 100, "127.0.0.1", "", nil); err != nil {
		t.Fatal(err)
	}
	lease, ok := srv.registry.GetLease("scan-api.example.com")
	if !ok {
		t.Fatal("lease not registered")
	}

	session := generateToken(16)
	srv.portalMap.Store("admin_session_"+session, PortalSessionData{Email: dev.Email, ExpiresAt: time.Now().Add(time.Hour)})

	save := func(body map[string]any) {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://example.com/api/portal/reservations/access-control", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "lfr_session", Value: session})
		w := httptest.NewRecorder()
		srv.handleUpdateReservationAccessControl(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("save %v: %d %s", body, w.Code, w.Body.String())
		}
	}
	stored := func() bool {
		t.Helper()
		res, err := srv.db.GetSubdomainReservationByName("scan-api", "example.com")
		if err != nil || res == nil {
			t.Fatalf("reading the reservation: %v", err)
		}
		return res.ScanRequestBodies
	}
	base := map[string]any{"subdomain": "scan-api", "domain": "example.com", "access_mode": "public", "passcode": "", "whitelist_ips": ""}
	with := func(v bool) map[string]any {
		m := map[string]any{"scan_request_bodies": v}
		for k, x := range base {
			m[k] = x
		}
		return m
	}

	save(with(true))
	if !stored() || !lease.ScansRequestBodies() {
		t.Fatalf("opting in: stored %v, live lease %v; want both true", stored(), lease.ScansRequestBodies())
	}

	save(base) // the Inspector / V1 shape: no scan_request_bodies at all
	if !stored() || !lease.ScansRequestBodies() {
		t.Fatalf("a save without the field switched the opt-in off: stored %v, live lease %v", stored(), lease.ScansRequestBodies())
	}

	save(with(false))
	if stored() || lease.ScansRequestBodies() {
		t.Fatalf("opting out: stored %v, live lease %v; want both false", stored(), lease.ScansRequestBodies())
	}
}

// TestScanRequestBodies_BothRegistrationPathsCarryTheOptIn: a tunnel whose reservation opted in
// must scan from the moment it registers, whichever half of the fleet it lands on. The direct path
// stamps its own lease; the edge path can only pass the flag to an edge in access_controls, since
// the edge has no database (#1367). Each path is read from its OWN delivery, as in
// TestBothRegistrationPathsPutTheSameAccessControlsInForce.
func TestScanRequestBodies_BothRegistrationPathsCarryTheOptIn(t *testing.T) {
	f := newPolicyFleet(t, nil, nil)
	ahead := time.Now().Add(24 * time.Hour)
	for _, sub := range []string{"scan-direct", "scan-edge"} {
		f.seedReservation(t, policyFleetUserID, sub, &ahead)
		row, err := f.srv.db.GetSubdomainReservationByName(sub, f.domain)
		if err != nil || row == nil {
			t.Fatalf("reading the seeded reservation %q: %v", sub, err)
		}
		row.ScanRequestBodies = true
		if err := f.srv.db.UpdateSubdomainReservation(row); err != nil {
			t.Fatal(err)
		}
	}

	f.registerWithAccessControls(t, "direct", "scan-direct", "", "")
	lease, ok := f.srv.registry.GetLease("scan-direct." + f.domain)
	if !ok || !lease.ScansRequestBodies() {
		t.Errorf("direct registration: lease found %v, scans bodies %v; want an opted-in lease", ok, ok && lease.ScansRequestBodies())
	}

	payload := []byte(`{"subdomain_prefix":"scan-edge","auth_token":"` + f.authToken + `","ports":[{"local_port":8080}],"domains":["` + f.domain + `"],"client_ip":"8.8.8.8"}`)
	req := httptest.NewRequest(http.MethodPost, "http://"+f.domain+"/api/internal/edge-register", bytes.NewReader(payload))
	req.Header.Set("X-Edge-Token", policyFleetEdgeToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("edge registration: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		AccessControls map[string]struct {
			ScanRequestBodies bool `json:"scan_request_bodies"`
		} `json:"access_controls"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if ac, ok := resp.AccessControls[f.domain]; !ok || !ac.ScanRequestBodies {
		t.Errorf("edge registration did not carry the opt-in to the edge: %s", rec.Body.String())
	}
}
