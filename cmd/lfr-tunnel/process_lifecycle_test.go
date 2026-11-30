package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/osutil"
)

func fastStopPoll(t *testing.T) {
	t.Helper()
	old := stopRequestPoll
	t.Cleanup(func() { stopRequestPoll = old })
	stopRequestPoll = 10 * time.Millisecond
}

// #2609: on Windows, -stop asks through a file; the tunnel turns it into the Ctrl+C it cannot
// receive, so it deregisters before exiting.
func TestStopRequestBecomesAnInterrupt(t *testing.T) {
	fastStopPoll(t)
	path := filepath.Join(t.TempDir(), "lfr-tunnel-mine.pid.stop")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 1)
	startStopRequestWatcher(ctx, path, sigs)

	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-sigs:
		if s != syscall.SIGINT {
			t.Errorf("got %v, want SIGINT: the stop must take the same path as Ctrl+C", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the stop request was not acted on")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the stop request was not removed after being acted on")
}

// A request left over from an earlier run must not stop the next one.
func TestStaleStopRequestIsIgnored(t *testing.T) {
	fastStopPoll(t)
	path := filepath.Join(t.TempDir(), "lfr-tunnel-mine.pid.stop")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 1)
	startStopRequestWatcher(ctx, path, sigs)

	select {
	case <-sigs:
		t.Fatal("a stop request from before the tunnel started stopped it")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestRequestStopWritesWhereTheTunnelWatches(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	if err := os.MkdirAll(filepath.Join(os.Getenv("HOME"), ".lfr-tunnel"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := requestStop("mine"); err != nil {
		t.Fatal(err)
	}
	path, err := client.TunnelStopRequestPath("mine")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no stop request at %s: %v", path, err)
	}
	if _, isPID := client.TunnelPIDFileSubdomain(filepath.Base(path)); isPID {
		t.Error("the stop request is mistaken for a pid file")
	}
	clearStopRequest("mine")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("clearStopRequest left the request behind")
	}
}

func TestWaitForExit(t *testing.T) {
	calls := 0
	if !waitForExit(func() bool { calls++; return calls < 3 }, time.Second, time.Millisecond) {
		t.Error("a process that exits within the budget was reported as still running")
	}
	if waitForExit(func() bool { return true }, 20*time.Millisecond, 5*time.Millisecond) {
		t.Error("a process that never exits was reported as exited")
	}
}

// #2621: the tray's own Disconnect must not close the tray.
func TestTrayStopWanted(t *testing.T) {
	if !trayStopWanted(func(string) string { return "" }) {
		t.Error("a -stop typed by a user must still close the tray (#2128)")
	}
	if trayStopWanted(func(k string) string {
		if k == client.StopKeepsTrayEnv {
			return "1"
		}
		return ""
	}) {
		t.Error("the tray's own -stop closed the tray")
	}
}

func withLifecycleGOOS(t *testing.T, goos string) {
	t.Helper()
	old := lifecycleGOOS
	t.Cleanup(func() { lifecycleGOOS = old })
	lifecycleGOOS = goos
}

// #2610: on Windows, `-gui` started from a console re-launches itself detached, once.
func TestTrayRelaunchesDetachedOnWindowsOnly(t *testing.T) {
	oldStart := startDetached
	t.Cleanup(func() { startDetached = oldStart })
	var started [][]string
	startDetached = func(exe string, args []string) (int, error) {
		started = append(started, args)
		return 4242, nil
	}
	noEnv := func(string) string { return "" }
	marked := func(k string) string {
		if k == osutil.DetachedChildEnv {
			return "1"
		}
		return ""
	}

	withLifecycleGOOS(t, "darwin")
	if relaunchTrayDetached([]string{"-gui"}, noEnv) || len(started) != 0 {
		t.Fatal("re-launched off Windows")
	}

	withLifecycleGOOS(t, goosWindowsName)
	if relaunchTrayDetached([]string{"-gui"}, marked) || len(started) != 0 {
		t.Fatal("the detached copy re-launched itself again")
	}
	if !relaunchTrayDetached([]string{"-gui", "-subdomain", "mine"}, noEnv) {
		t.Fatal("-gui from a console on Windows was not re-launched detached")
	}
	if len(started) != 1 || len(started[0]) != 3 || started[0][0] != "-gui" || started[0][2] != "mine" {
		t.Errorf("re-launched with %v, want the same arguments", started)
	}

	startDetached = func(string, []string) (int, error) { return 0, errors.New("access denied") }
	if relaunchTrayDetached([]string{"-gui"}, noEnv) {
		t.Error("a failed re-launch must fall back to running the tray here")
	}
}

func TestTrayNameFollowsThePlatform(t *testing.T) {
	withLifecycleGOOS(t, "darwin")
	if trayName() != "menu-bar app" {
		t.Errorf("macOS: %q", trayName())
	}
	withLifecycleGOOS(t, goosWindowsName)
	if trayName() != "tray" {
		t.Errorf("Windows: %q", trayName())
	}
}

// stopTray itself honours the mark: the tray's own Disconnect never even looks for the tray.
func TestStopTrayLeavesTheTrayThatAsked(t *testing.T) {
	old := trayPIDPath
	t.Cleanup(func() { trayPIDPath = old })
	looked := false
	trayPIDPath = func() (string, error) {
		looked = true
		return filepath.Join(t.TempDir(), "gui.pid"), nil
	}

	t.Setenv(client.StopKeepsTrayEnv, "1")
	stopTray()
	if looked {
		t.Fatal("the tray's own -stop went looking for the tray to close it")
	}

	t.Setenv(client.StopKeepsTrayEnv, "")
	stopTray()
	if !looked {
		t.Error("a -stop typed by a user no longer closes the tray (#2128)")
	}
}
