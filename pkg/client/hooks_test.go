package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"
)

func TestExecuteHook_Success(t *testing.T) {
	tmpDir := t.TempDir()
	outPath := filepath.Join(tmpDir, "hook_env.txt")

	var scriptCmd string
	if runtime.GOOS == "windows" {
		scriptCmd = "echo %LFT_EVENT% > " + outPath
	} else {
		scriptCmd = "echo $LFT_EVENT > " + outPath
	}

	env := map[string]string{
		"LFT_NODE_ID": "edge-us",
	}

	err := ExecuteHook("warning_received", scriptCmd, env)
	if err != nil {
		t.Fatalf("expected ExecuteHook to succeed, got %v", err)
	}

	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("failed to read output file: %v", err)
	}

	if len(data) == 0 {
		t.Errorf("expected non-empty output in hook_env.txt")
	}
}

func TestExecuteHook_EmptyCmdIgnored(t *testing.T) {
	err := ExecuteHook("starting", "", nil)
	if err != nil {
		t.Fatalf("expected empty command to be ignored without error, got %v", err)
	}
}

// A hook that exits non-zero is reported to the caller, never swallowed. RunHook is what
// decides to ignore it; ExecuteHook's job is to say what happened.
func TestExecuteHook_NonZeroExitReported(t *testing.T) {
	cmd := "exit 3"
	if runtime.GOOS == "windows" {
		cmd = "exit /b 3"
	}
	if err := ExecuteHook(HookStopping, cmd, nil); err == nil {
		t.Fatal("expected a non-zero exit to be reported as an error")
	}
}

// The timeout is the whole reason a user script cannot wedge the client. Exercised with a
// shortened bound so the assertion is about the mechanism, not about waiting 15 seconds.
func TestExecuteHook_TimesOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh and sleep")
	}
	defer shortenHookBounds(t, 100*time.Millisecond, 100*time.Millisecond)()

	start := time.Now()
	err := ExecuteHook(HookStarted, "sleep 3", nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected a hook that outlives the timeout to return an error")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("hook was not bounded: returned after %s", elapsed)
	}
}

// The timeout kills the hook process; it does not close the pipes CombinedOutput is reading.
// A hook that backgrounds a child inheriting stdout therefore holds those pipes open after
// its parent is dead, and without cmd.WaitDelay the client blocks in cmd.Wait for as long as
// the grandchild lives -- the "a hook hangs the client forever" defect, reached through a
// hook that did nothing unusual. "sleep 3 & sleep 3" is exactly that shape.
func TestExecuteHook_BackgroundedChildDoesNotHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh and sleep")
	}
	defer shortenHookBounds(t, 100*time.Millisecond, 100*time.Millisecond)()

	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		err := ExecuteHook(HookStarted, "sleep 3 & sleep 3", nil)
		if err == nil {
			t.Error("expected the killed hook to be reported as a timeout")
		}
		done <- time.Since(start)
	}()

	select {
	case elapsed := <-done:
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("hook was not bounded: returned after %s", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExecuteHook never returned: the output pipes outlived the killed process")
	}
}

func shortenHookBounds(t *testing.T, timeout, waitDelay time.Duration) func() {
	t.Helper()
	prevTimeout, prevWait := hookTimeout, hookWaitDelay
	hookTimeout, hookWaitDelay = timeout, waitDelay
	return func() { hookTimeout, hookWaitDelay = prevTimeout, prevWait }
}

// hookRecorder stands in for the real executor so the wiring can be asserted without
// spawning anything.
type hookRecorder struct {
	mu     sync.Mutex
	calls  []hookCall
	fired  chan hookCall
	result error
}

type hookCall struct {
	event   string
	hookCmd string
	env     map[string]string
}

func newHookRecorder() *hookRecorder {
	return &hookRecorder{fired: make(chan hookCall, 8)}
}

func (r *hookRecorder) run(_ context.Context, event, hookCmd string, env map[string]string) error {
	call := hookCall{event: event, hookCmd: hookCmd, env: env}
	r.mu.Lock()
	r.calls = append(r.calls, call)
	res := r.result
	r.mu.Unlock()
	r.fired <- call
	return res
}

func (r *hookRecorder) events() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.calls))
	for _, c := range r.calls {
		out = append(out, c.event)
	}
	return out
}

func engineWithRecorder(t *testing.T, hooks config.ClientHooksConfig) (*InterceptorEngine, *hookRecorder) {
	t.Helper()
	e := NewInterceptorEngine("127.0.0.1", nil)
	r := newHookRecorder()
	e.hookExec = r.run
	e.SetHooks(hooks)
	return e, r
}

func TestRunHook_FiresConfiguredHookWithDocumentedEnv(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{Started: "/usr/local/bin/on-started.sh"})
	e.SetSubdomainDetails("peter", "peter-se", true, false)

	e.RunHook(HookStarted, map[string]string{"LFT_FAILOVER_REGION": "apac"})

	if got := rec.events(); len(got) != 1 || got[0] != HookStarted {
		t.Fatalf("expected exactly one started hook, got %v", got)
	}
	call := rec.calls[0]
	if call.hookCmd != "/usr/local/bin/on-started.sh" {
		t.Errorf("wrong command: %q", call.hookCmd)
	}
	for _, key := range []string{"LFT_NODE_ID", "LFT_SECONDS_REMAINING", "LFT_FAILOVER_REGION", "LFT_SUBDOMAIN"} {
		if _, ok := call.env[key]; !ok {
			t.Errorf("every hook must receive %s; env was %v", key, call.env)
		}
	}
	if call.env["LFT_FAILOVER_REGION"] != "apac" {
		t.Errorf("caller-supplied LFT_FAILOVER_REGION was not applied: %v", call.env)
	}
	if call.env["LFT_SUBDOMAIN"] != "peter-se" {
		t.Errorf("LFT_SUBDOMAIN should be the leased prefix, got %q", call.env["LFT_SUBDOMAIN"])
	}
	if call.env["LFT_SECONDS_REMAINING"] != "0" {
		t.Errorf("with no shutdown announced LFT_SECONDS_REMAINING should be 0, got %q", call.env["LFT_SECONDS_REMAINING"])
	}
}

// The overwhelmingly common configuration is no hooks at all. That path must not reach the
// executor -- not merely execute an empty string.
func TestRunHook_UnconfiguredEventIsNoOp(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{Started: "echo only-started"})

	for _, event := range []string{HookWarningReceived, HookStopping, HookStopped, HookStarting} {
		e.RunHook(event, nil)
	}
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("unconfigured events must not execute anything, got %v", got)
	}

	e.RunHook("not_a_real_event", nil)
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("an unknown event name must be inert, got %v", got)
	}
}

// The zero ClientHooksConfig is the default for every user who has never opened the config
// file, so it is the path that must cost nothing.
func TestRunHook_ZeroConfigIsNoOp(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{})
	for _, event := range []string{HookWarningReceived, HookStopping, HookStopped, HookStarting, HookStarted} {
		e.RunHook(event, nil)
	}
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("a zero hooks config must execute nothing, got %v", got)
	}
}

// Documented contract: a non-zero exit is reported and discarded. It must not propagate, and
// it must not stop the next transition's hook from firing.
func TestRunHook_FailureDoesNotBlockTheNextTransition(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{Stopping: "false", Stopped: "true"})
	rec.result = errors.New("hook exited 1")

	e.RunHook(HookStopping, nil)
	e.RunHook(HookStopped, nil)

	if got := rec.events(); len(got) != 2 || got[0] != HookStopping || got[1] != HookStopped {
		t.Fatalf("a failing hook must not suppress the following one, got %v", got)
	}
}

// End to end through the real executor, with harmless shell builtins, to prove RunHook's
// default path really executes and really ignores the exit status.
func TestRunHook_RealExecutorIgnoresExitStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh builtins")
	}
	marker := filepath.Join(t.TempDir(), "ran")

	e := NewInterceptorEngine("127.0.0.1", nil)
	e.SetHooks(config.ClientHooksConfig{Stopping: "touch " + marker + "; false"})
	e.RunHook(HookStopping, nil) // must return, despite the hook exiting non-zero

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the configured hook did not actually run: %v", err)
	}
}

// The one lifecycle point that lives inside pkg/client: a gateway shutdown announcement.
func TestNoteShutdownWarning_FiresWarningReceivedHook(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{WarningReceived: "/usr/local/bin/on-warning.sh"})
	e.SetSubdomainDetails("peter", "peter-se", true, false)

	e.noteShutdownWarning(&NodeShutdownWarning{
		Type:             "node_shutdown_warning",
		NodeID:           "edge-in",
		SecondsRemaining: 300,
		ShutdownAt:       time.Now().Add(5 * time.Minute).Unix(),
		Reason:           "scheduled stop",
	})

	select {
	case call := <-rec.fired:
		if call.event != HookWarningReceived {
			t.Fatalf("expected warning_received, got %q", call.event)
		}
		if call.env["LFT_NODE_ID"] != "edge-in" {
			t.Errorf("LFT_NODE_ID should name the announcing gateway, got %q", call.env["LFT_NODE_ID"])
		}
		if call.env["LFT_SECONDS_REMAINING"] != "300" {
			t.Errorf("LFT_SECONDS_REMAINING should be the announced countdown, got %q", call.env["LFT_SECONDS_REMAINING"])
		}
		if call.env["LFT_SUBDOMAIN"] != "peter-se" {
			t.Errorf("LFT_SUBDOMAIN should be the leased prefix, got %q", call.env["LFT_SUBDOMAIN"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("warning_received hook never fired for an announced gateway shutdown")
	}
}

// Warnings repeat on every heartbeat for the whole countdown. The hook is per announcement,
// not per heartbeat -- otherwise a five-minute warning runs the user's script ~150 times.
func TestNoteShutdownWarning_HookFiresOncePerAnnouncement(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{WarningReceived: "/usr/local/bin/on-warning.sh"})
	at := time.Now().Add(5 * time.Minute).Unix()

	for i := 0; i < 3; i++ {
		e.noteShutdownWarning(&NodeShutdownWarning{
			Type:             "node_shutdown_warning",
			NodeID:           "edge-in",
			SecondsRemaining: 300 - i,
			ShutdownAt:       at,
		})
	}

	select {
	case <-rec.fired:
	case <-time.After(5 * time.Second):
		t.Fatal("warning_received hook never fired")
	}
	select {
	case call := <-rec.fired:
		t.Fatalf("repeat heartbeats must not re-fire the hook, but %s fired again", call.event)
	case <-time.After(500 * time.Millisecond):
	}
}

// LFT_NODE_ID and LFT_SECONDS_REMAINING default from the pending announcement, so the hooks
// fired later in the move still know which gateway is being left and how long it has.
func TestRunHook_ShutdownContextCarriesThroughTheMove(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{Stopping: "/usr/local/bin/on-stopping.sh"})
	e.noteShutdownWarning(&NodeShutdownWarning{
		Type:             "node_shutdown_warning",
		NodeID:           "edge-in",
		SecondsRemaining: 300,
		ShutdownAt:       time.Now().Add(5 * time.Minute).Unix(),
	})

	e.RunHook(HookStopping, nil)

	var stopping *hookCall
	deadline := time.After(5 * time.Second)
	for stopping == nil {
		select {
		case call := <-rec.fired:
			if call.event == HookStopping {
				c := call
				stopping = &c
			}
		case <-deadline:
			t.Fatal("stopping hook never fired")
		}
	}
	if stopping.env["LFT_NODE_ID"] != "edge-in" {
		t.Errorf("LFT_NODE_ID should still name the gateway being left, got %q", stopping.env["LFT_NODE_ID"])
	}
	if stopping.env["LFT_SECONDS_REMAINING"] == "0" {
		t.Errorf("LFT_SECONDS_REMAINING should count down to the announced stop, got %q", stopping.env["LFT_SECONDS_REMAINING"])
	}
}

// #2722: a hook running when the client is stopped held the stop for up to hookTimeout, and
// -stop force-killed the client before it could sign off. A stop now ends it like the timeout
// does -- and is not a hook failure: the transition was abandoned, not failed.
func TestExecuteHookContext_StopEndsARunningHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh and sleep")
	}
	defer shortenHookBounds(t, 5*time.Second, 200*time.Millisecond)()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)

	start := time.Now()
	err := ExecuteHookContext(ctx, HookStopped, "sleep 30", nil)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a stop at 100ms ended the hook after %s; it ran on to the %s timeout", took.Round(time.Millisecond), hookTimeout)
	}
	if err != nil {
		t.Errorf("a hook ended by the stop was reported as failing: %v", err)
	}
}

// The session loop runs stopped and then starting. Once the client is stopping, the second must
// not start at all -- it would hold the stop for another hookTimeout.
func TestRunHookContext_NoHookStartsOnceStopped(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{Stopped: "on-stopped.sh", Starting: "on-starting.sh"})
	ctx, cancel := context.WithCancel(context.Background())

	e.RunHookContext(ctx, HookStopped, nil)
	cancel()
	e.RunHookContext(ctx, HookStarting, nil)

	if got := rec.events(); len(got) != 1 || got[0] != HookStopped {
		t.Errorf("hooks run = %v, want only %q: no hook may start once the client is stopping", got, HookStopped)
	}
}

// BOUNDING: RunHook, for callers outside the session loop, is unaffected.
func TestRunHook_StillRunsWithoutAStopContext(t *testing.T) {
	e, rec := engineWithRecorder(t, config.ClientHooksConfig{Started: "on-started.sh"})
	e.RunHook(HookStarted, nil)
	if got := rec.events(); len(got) != 1 {
		t.Errorf("RunHook ran %v, want the started hook", got)
	}
}

// The production shape the test above cannot see: it shortens hookWaitDelay, and `sleep 30` is
// exec'd by the shell, so killing the shell kills the hook. A script that forks its own children
// leaves them holding the output pipes after the shell is killed, and the stop then waits out
// the real hookWaitDelay. That must stay well inside -stop's force-kill bound (#2722).
func TestExecuteHookContext_StopEndsAForkingHookPromptly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh and sleep")
	}
	defer shortenHookBounds(t, 10*time.Second, hookWaitDelay)() // the REAL wait delay
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)

	start := time.Now()
	// Short sleeps: the backgrounded one outlives the test by this long.
	err := ExecuteHookContext(ctx, HookStarted, "sleep 4 & sleep 4", nil)
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Errorf("a stop at 100ms ended a forking hook after %s (hookWaitDelay %s); -stop force-kills soon after", took.Round(time.Millisecond), hookWaitDelay)
	}
	if err != nil {
		t.Errorf("a hook ended by the stop was reported as failing: %v", err)
	}
}

// markerHook returns a hook that starts a background child, which writes started at once and
// marker about two seconds later; the hook then either exits at once (keepRunning false) or runs
// on for 30 seconds. The child's output goes nowhere, so on Unix it never holds the hook's output
// pipes. (On Windows cmd.exe hands the child its inheritable pipe handles regardless.)
func markerHook(t *testing.T, keepRunning bool) (hookCmd, started, marker string) {
	t.Helper()
	dir := t.TempDir()
	started = filepath.Join(dir, "child-started")
	marker = filepath.Join(dir, "child-ran")
	if runtime.GOOS == "windows" {
		child := filepath.Join(dir, "child.cmd")
		script := "@type nul > " + started + "\r\n@ping -n 3 127.0.0.1 >nul\r\n@type nul > " + marker + "\r\n"
		if err := os.WriteFile(child, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		hookCmd = "start /b " + child + " >nul 2>&1"
		if keepRunning {
			hookCmd += " & ping -n 30 127.0.0.1 >nul"
		}
		return hookCmd, started, marker
	}
	hookCmd = "(touch '" + started + "'; sleep 2; touch '" + marker + "') >/dev/null 2>&1 &"
	if keepRunning {
		hookCmd += " sleep 30"
	}
	return hookCmd, started, marker
}

// waitForFile polls for path, so a test ends the hook only once its child really exists: ended
// before then, there is no child to outlive it, and the test would pass on the old code.
func waitForFile(t *testing.T, path string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the hook's child never started (no %s after %s)", filepath.Base(path), within)
}

// assertChildNeverRan waits past the moment the hook's background child would have written its
// marker, and fails if it did: the child outlived the hook that was ended.
func assertChildNeverRan(t *testing.T, marker string) {
	t.Helper()
	time.Sleep(3500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the hook was ended, but a child it had started ran on and did its work afterwards")
	}
}

// #2727: a stop ended the hook's shell and nothing else. Whatever the script had started ran on,
// against a tunnel that had since stopped.
func TestExecuteHookContext_StopEndsTheHooksChildrenToo(t *testing.T) {
	hookCmd, started, marker := markerHook(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- ExecuteHookContext(ctx, HookStopping, hookCmd, nil) }()
	waitForFile(t, started, 5*time.Second)
	cancel()

	if err := <-result; err != nil {
		t.Errorf("a hook ended by the stop was reported as failing: %v", err)
	}
	assertChildNeverRan(t, marker)
}

// #2727: the same for the timeout, the path that predates #2722.
func TestExecuteHook_TimeoutEndsTheHooksChildrenToo(t *testing.T) {
	defer shortenHookBounds(t, time.Second, hookWaitDelay)()
	hookCmd, started, marker := markerHook(t, true)

	if err := ExecuteHook(HookStarted, hookCmd, nil); err == nil {
		t.Error("a hook ended by its timeout was not reported as timing out")
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatal("the hook's child had not started when the timeout ended the hook; nothing was tested")
	}
	assertChildNeverRan(t, marker)
}

// #2727: warning_received runs with no stop context, and on Unix a hook's process group is out of
// reach of Ctrl+C at the terminal. The client's stop ends it through EndRunningHooks.
func TestEndRunningHooks_EndsAHookWithNoStopContext(t *testing.T) {
	hookCmd, started, marker := markerHook(t, true)
	returned := make(chan error, 1)
	go func() { returned <- ExecuteHook(HookWarningReceived, hookCmd, nil) }()
	waitForFile(t, started, 5*time.Second)

	if n := EndRunningHooks(); n != 1 {
		t.Errorf("EndRunningHooks ended %d hooks, want the 1 running", n)
	}
	select {
	case err := <-returned:
		if err == nil {
			t.Error("a hook ended by EndRunningHooks was reported as having succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the hook ran on after EndRunningHooks")
	}
	assertChildNeverRan(t, marker)
	if n := EndRunningHooks(); n != 0 {
		t.Errorf("a finished hook was still counted as running: EndRunningHooks ended %d", n)
	}
}

// BOUNDING: only an ended hook takes its children with it. One that exits by itself keeps the
// background process it deliberately started.
func TestExecuteHook_AHookThatExitsKeepsItsBackgroundChild(t *testing.T) {
	hookCmd, _, marker := markerHook(t, false)

	// Not asserted: on Windows the child holds the inherited output pipe, so the hook is reported
	// as "WaitDelay expired". What matters here is the child.
	if err := ExecuteHook(HookStarted, hookCmd, nil); err != nil {
		t.Logf("the hook returned %v", err)
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("a hook that exited normally lost the background child it started")
}
