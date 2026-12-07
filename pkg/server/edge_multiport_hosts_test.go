package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	chserver "github.com/jpillora/chisel/server"

	"lfr-tunnel/pkg/config"
	"lfr-tunnel/pkg/db"
)

// A tunnel with two ports held by an edge has two hosts: sub for the first port and sub-8081
// for the second. Central only recorded the first, so the second got no DNS record and no
// route, reached central through the wildcard and answered 404 (#2648). Every host the edge
// serves must be published, routable from central, and withdrawn on deregister.
func TestEdgeHeldMultiPortTunnelPublishesAndRoutesEveryHost(t *testing.T) {
	tmpDir := t.TempDir()
	hash := sha256.Sum256([]byte("sa-edge-secret"))

	cfg := config.DefaultServerConfig()
	cfg.DBPath = filepath.Join(tmpDir, "control.db")
	cfg.Domains = []string{"lfr-demo.se"}
	cfg.DisableBackupScheduler = true
	cfg.AllowClientAutoReservation = true
	cfg.EdgeNodes = []config.EdgeNodeConfig{{ID: "sa", TokenHash: hex.EncodeToString(hash[:]), URL: "https://sa.lfr-demo.se"}}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		srv.Stop()
		time.Sleep(50 * time.Millisecond) // prevent SQLite cleanup races
	}()
	pub, hook := newTestPublisher(time.Millisecond)
	srv.dns = pub

	if err := srv.db.CreateUser(&db.User{ID: "u1", Email: "u1@example.com", Role: "user", Status: "approved"}); err != nil {
		t.Fatalf("creating user: %v", err)
	}
	patHash := sha256.Sum256([]byte("pat-u1"))
	if err := srv.db.CreatePAT(&db.PersonalAccessToken{UserID: "u1", TokenHash: hex.EncodeToString(patHash[:]), Name: "t", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("creating PAT: %v", err)
	}

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "http://lfr-demo.se"+path, bytes.NewReader([]byte(body)))
		req.Header.Set("X-Edge-Token", "sa-edge-secret")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	rec := post("/api/internal/edge-register", `{
		"subdomain_prefix": "demobbs",
		"auth_token": "pat-u1",
		"ports": [{"local_port": 8080}, {"local_port": 8081}],
		"domains": ["lfr-demo.se"],
		"client_ip": "8.8.8.8",
		"client_version": "`+config.Version+`",
		"client_os": "windows"
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("edge-register: %d %s", rec.Code, rec.Body.String())
	}

	for _, host := range []string{"demobbs.lfr-demo.se", "demobbs-8081.lfr-demo.se"} {
		waitForPublished(t, pub, host, "sa.lfr-demo.se")
		if _, nodeID, ok := srv.resolveRemoteRouteForHost(host); !ok || nodeID != "sa" {
			t.Errorf("central cannot route %s to the edge holding it (node %q, ok %v)", host, nodeID, ok)
		}
	}

	rec = post("/api/internal/edge-deregister", `{"user_id": "u1", "subdomain": "demobbs"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("edge-deregister: %d %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	want := []string{"delete demobbs.lfr-demo.se", "delete demobbs-8081.lfr-demo.se"}
	for time.Now().Before(deadline) {
		calls := hook.seen()
		if slices.Contains(calls, want[0]) && slices.Contains(calls, want[1]) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("deregister did not withdraw every host; hook calls: %v", hook.seen())
}

// The edge names the hosts; central rebuilds them. Both must use the same rule, so this pins
// leaseHostnames against what Registry.Register actually creates.
func TestLeaseHostnamesMatchesRegister(t *testing.T) {
	chiselServer, err := chserver.NewServer(&chserver.Config{Reverse: true})
	if err != nil {
		t.Fatalf("chisel server: %v", err)
	}
	r := NewRegistry(chiselServer)
	ports := []PortMapping{{LocalPort: 8080}, {LocalPort: 8081}, {LocalPort: 9000, NameSuffix: "api"}}
	domains := []string{"lfr-demo.se", "lfr-demo.online"}
	if _, _, err := r.Register("u1", "demobbs", ports, domains, 0, "", "", nil); err != nil {
		t.Fatalf("Register: %v", err)
	}
	var registered []string
	for host := range r.leases {
		registered = append(registered, host)
	}
	got := leaseHostnames("demobbs", ports, domains)
	slices.Sort(registered)
	slices.Sort(got)
	if !slices.Equal(got, registered) {
		t.Errorf("leaseHostnames = %v, Register created %v", got, registered)
	}
}
