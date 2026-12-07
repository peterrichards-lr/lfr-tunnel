package client

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// isolateHome points the state directory at a temp dir for this test.
func isolateHome(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func inspectorStub(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/info" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// A live tunnel for the name -- its process running, its Inspector answering -- is reported,
// so a second foreground start can refuse instead of taking its lease over (#2650).
func TestRunningTunnelReportsALiveTunnel(t *testing.T) {
	isolateHome(t)
	url := inspectorStub(t)
	if err := WriteState("demobbs", &ClientState{PID: os.Getppid(), InspectorURL: url}); err != nil {
		t.Fatal(err)
	}
	got := RunningTunnel("demobbs")
	if got == nil || got.PID != os.Getppid() {
		t.Fatalf("RunningTunnel = %+v, want the live tunnel (PID %d)", got, os.Getppid())
	}
	if RunningTunnel("other") != nil {
		t.Error("a different name was reported as running")
	}
}

// Nothing that is not demonstrably a running lfr-tunnel may block a start.
func TestRunningTunnelIgnoresWhatIsNotALiveTunnel(t *testing.T) {
	url := inspectorStub(t)
	cases := map[string]ClientState{
		// The OS may have handed a crashed run's PID to an unrelated program; no Inspector
		// answers for it.
		"PID running but no Inspector": {PID: os.Getppid(), InspectorURL: "http://127.0.0.1:1"},
		"no Inspector URL":             {PID: os.Getppid()},
		// The process reading its own state file, e.g. after a failover rewrites it.
		"this process": {PID: os.Getpid(), InspectorURL: url},
		"no PID":       {InspectorURL: url},
	}
	for name, st := range cases {
		t.Run(name, func(t *testing.T) {
			isolateHome(t)
			st := st
			if err := WriteState("demobbs", &st); err != nil {
				t.Fatal(err)
			}
			if got := RunningTunnel("demobbs"); got != nil {
				t.Errorf("RunningTunnel = %+v, want nil", got)
			}
		})
	}
	t.Run("no state file", func(t *testing.T) {
		isolateHome(t)
		if got := RunningTunnel("demobbs"); got != nil {
			t.Errorf("RunningTunnel = %+v, want nil", got)
		}
	})
}
