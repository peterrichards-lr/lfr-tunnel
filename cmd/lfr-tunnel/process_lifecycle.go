package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"syscall"
	"time"

	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/osutil"
)

// How the client starts and stops its own processes on Windows (#2609, #2610, #2621).
//
// Windows has no way for one process to send another a Ctrl+C unless they share a console, and
// a detached background tunnel shares none. So `-stop` there used to fail to signal, wait out a
// timeout and force-kill -- the tunnel never deregistered. It now asks through a stop-request
// file the tunnel watches for, and the tunnel takes its normal Ctrl+C path.

const goosWindowsName = "windows"

// lifecycleGOOS is the platform these decisions are made for. A variable so the Windows branches
// can be tested on any host.
var lifecycleGOOS = runtime.GOOS

// stopRequestPoll is how often a Windows background tunnel checks for a stop request.
var stopRequestPoll = 250 * time.Millisecond

// deregisterTimeout bounds the best-effort deregistration a stopping tunnel sends before it
// closes. The tunnel only cancels its session once that returns, so every -stop wait has to
// cover it.
const deregisterTimeout = 3 * time.Second

// registrationStopGrace is how long a registration already in flight when the client is stopped
// is allowed to finish (#2721). Cutting it off at once does not stop the gateway: the handler
// completes and the lease exists, but the client never learns its token and cannot sign it off.
// Given a moment to answer, the late session is signed off like any other.
const registrationStopGrace = time.Second

// windowsStopWait is how long -stop gives a Windows tunnel to act on a stop request: one poll,
// plus an in-flight registration's grace and its sign-off, plus margin.
const windowsStopWait = 7 * time.Second

// unixStopWait is the same on macOS and Linux, where SIGINT arrives at once so there is no poll.
// It was 2s, shorter than the deregistration alone, so -stop force-killed every tunnel whose
// gateway did not answer quickly -- routinely, once failover stopped giving up (#2714).
const unixStopWait = registrationStopGrace + deregisterTimeout + 2*time.Second

// startStopRequestWatcher turns a stop-request file into the same shutdown a Ctrl+C causes. A
// request left over from an earlier run is removed before it returns, so it cannot stop this one.
// A second request is delivered like a second Ctrl+C: force quit.
func startStopRequestWatcher(ctx context.Context, path string, sigs chan<- os.Signal) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Debug("could not clear an old stop request", "path", path, "error", err)
	}
	go watchStopRequest(ctx, path, sigs)
}

func watchStopRequest(ctx context.Context, path string, sigs chan<- os.Signal) {
	ticker := time.NewTicker(stopRequestPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := os.Stat(path); err != nil {
				continue
			}
			if err := os.Remove(path); err != nil {
				slog.Debug("could not remove the stop request", "path", path, "error", err)
			}
			select {
			case sigs <- syscall.SIGINT:
			default:
			}
		}
	}
}

// requestStop asks the background tunnel for sub to shut down, through its stop-request file.
func requestStop(sub string) error {
	path, err := client.TunnelStopRequestPath(sub)
	if err != nil {
		return err
	}
	return os.WriteFile(path, nil, 0o600)
}

// clearStopRequest removes a stop request that was not consumed (the tunnel was killed instead).
func clearStopRequest(sub string) {
	path, err := client.TunnelStopRequestPath(sub)
	if err != nil {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Debug("could not remove an unconsumed stop request", "path", path, "error", err)
	}
}

// waitForExit polls running until it reports false or budget is spent, and reports whether the
// process exited.
func waitForExit(running func() bool, budget, step time.Duration) bool {
	for waited := time.Duration(0); waited < budget; waited += step {
		if !running() {
			return true
		}
		time.Sleep(step)
	}
	return !running()
}

// trayName is what the tray is called on this platform, for messages.
func trayName() string {
	if lifecycleGOOS == "darwin" {
		return "menu-bar app"
	}
	return "tray"
}

// trayPIDPath is where stopTray finds the tray. A variable so a test can see whether it looked.
var trayPIDPath = client.GUIPIDPath

// trayStopWanted reports whether this -stop should also close the tray: not when the tray itself
// ran it, for its Disconnect (#2621).
func trayStopWanted(getenv func(string) string) bool {
	return getenv(client.StopKeepsTrayEnv) != "1"
}

// startDetached starts exe with args as a detached process and returns its pid. A variable so the
// tray re-launch can be tested without starting anything.
var startDetached = func(exe string, args []string) (int, error) {
	cmd := osutil.BackgroundCommand(exe, args...)
	cmd.Dir = "."
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	return cmd.Process.Pid, nil
}

// relaunchTrayDetached re-launches `-gui` as a detached process on Windows, so the tray does not
// belong to the console it was started from (#2610): closing that PowerShell window, or the one
// the Run dialog opens, used to close the tray and any tunnel it had started. Returns true when
// the detached copy was started and this process should exit.
//
// The copy is marked (osutil.DetachedChildEnv) and runs the tray itself. Startup at sign-in, which
// launches `-gui` hidden, takes the same path: it simply ends up detached too.
func relaunchTrayDetached(args []string, getenv func(string) string) bool {
	if lifecycleGOOS != goosWindowsName || getenv(osutil.DetachedChildEnv) == "1" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		slog.Info(fmt.Sprintf("[Warning] Could not start the tray detached (%v); it will close if this window is closed.", err))
		return false
	}
	pid, err := startDetached(exe, args)
	if err != nil {
		slog.Info(fmt.Sprintf("[Warning] Could not start the tray detached (%v); it will close if this window is closed.", err))
		return false
	}
	slog.Info(fmt.Sprintf("[Client] Tray started (PID %d). You can close this window.", pid))
	return true
}
