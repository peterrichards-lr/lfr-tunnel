package client

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"lfr-tunnel/pkg/config"
	"lfr-tunnel/pkg/osutil"
)

// Lifecycle event names. Each is both a YAML key under `hooks:` in the client config
// (config.ClientHooksConfig) and the value the hook sees in LFT_EVENT, so the two cannot
// drift apart -- hookCommandFor below is the only place that maps between them.
const (
	HookWarningReceived = "warning_received"
	HookStopping        = "stopping"
	HookStopped         = "stopped"
	HookStarting        = "starting"
	HookStarted         = "started"
)

// hookTimeout bounds a single hook run. A hook is arbitrary user-supplied shell, so it is
// assumed to be capable of hanging; the tunnel's own lifecycle must never depend on one
// returning.
//
// A var rather than a const only so the bound itself can be tested without a 15s test --
// same pattern and same reason as shutdownMigrationPollInterval in interceptor.go. Nothing
// in the product writes it.
var hookTimeout = 15 * time.Second

// hookWaitDelay bounds the *read* of the hook's output, which the timeout above does not.
// CommandContext kills the process on deadline, but CombinedOutput then keeps waiting on the
// output pipes -- and a hook that backgrounds a child inheriting stdout leaves those pipes
// open after their parent is dead, so cmd.Wait blocks forever. WaitDelay force-closes them
// (see exec.Cmd.WaitDelay), which is what actually makes "bounded at 15s" true.
//
// Since #2727 an ended hook takes its whole process tree with it, which closes the pipes too; this
// remains the bound for a descendant that escaped the tree (on Unix, one orphaned before the hook
// was ended, which the sweep of #2752 cannot trace back to it; on Windows, one started before the
// hook joined its job object).
//
// One second, not the five it was (#2722). CommandContext kills only the shell, so a script
// hook whose own children (curl, sleep, a second script) are still running holds the pipes
// open, and a stop ended such a hook only after this whole delay -- most of the six seconds
// -stop allows before it force-kills the client. Output a killed hook writes after that is not
// worth holding a stop for.
var hookWaitDelay = 1 * time.Second

// ExecuteHook runs a user-configured lifecycle hook command with contextual environment variables.
// A 15-second timeout safeguard is enforced to prevent hanging scripts from blocking connection loops.
func ExecuteHook(event string, hookCmd string, env map[string]string) error {
	return ExecuteHookContext(context.Background(), event, hookCmd, env)
}

// ExecuteHookContext is ExecuteHook bounded by parent as well as by hookTimeout (#2722).
//
// The session loop runs its hooks synchronously, by design (#1708), so a hook in progress when
// the user stops the client used to hold the stop for up to hookTimeout -- and the loop then
// started the next one. -stop force-kills after a few seconds, so the client died before it
// could sign off from its gateway. Now a stop ends a running hook the way the timeout does, and
// a hook is not started at all once parent is done.
//
// Neither is a hook failure. The transition the hook observes was abandoned, not failed, so the
// result is nil and nothing is reported as client_hook_failed.
func ExecuteHookContext(parent context.Context, event string, hookCmd string, env map[string]string) error {
	if strings.TrimSpace(hookCmd) == "" {
		return nil
	}
	if parent.Err() != nil {
		slog.Info(fmt.Sprintf("[Client Hook] Not running the %s hook: the client is stopping.", event))
		return nil
	}

	ctx, cancel := context.WithTimeout(parent, hookTimeout)
	defer cancel()

	slog.Info(fmt.Sprintf("[Client Hook] Executing %s hook: %s...", event, hookCmd))

	cmd := hookCommand(ctx, hookCmd)
	cmd.WaitDelay = hookWaitDelay
	// Ending the hook -- timeout or stop -- ends everything it started, not only the shell (#2727).
	tree := osutil.EndTreeOnCancel(cmd)

	// Inherit system environment variables and append LFT_* context
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, fmt.Sprintf("LFT_EVENT=%s", event))
	for k, v := range env {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}

	out, err := tree.CombinedOutput()
	if err != nil {
		if parent.Err() != nil {
			slog.Info(fmt.Sprintf("[Client Hook] Ended the %s hook early: the client is stopping.", event))
			return nil
		}
		if ctx.Err() == context.DeadlineExceeded {
			slog.Info(fmt.Sprintf("[Client Hook Error] %s hook timed out after %s: %s", event, hookTimeout, hookCmd))
			return fmt.Errorf("%s hook timed out after %s", event, hookTimeout)
		}
		slog.Info(fmt.Sprintf("[Client Hook Error] %s hook failed: %v (output: %s)", event, err, strings.TrimSpace(string(out))))
		return err
	}

	slog.Info(fmt.Sprintf("[Client Hook] Successfully completed %s hook.", event))
	return nil
}

// EndRunningHooks ends every hook still running, with everything each one started (#2727), and
// returns how many it ended. The client calls it when it is told to stop.
//
// A hook's cancel already does this for the session loop's hooks, but not for warning_received,
// which runs with no stop context. And on Unix a hook leads a process group of its own, so Ctrl+C
// at the terminal no longer reaches it directly: without this, a hook could outlive the client.
func EndRunningHooks() int {
	return osutil.EndAllTrees()
}

// hookCommand builds the process for one hook. On Windows it runs without a console window
// (#2674): a background client has no console, so a plain `cmd.exe /c` opened a window of its own
// for every hook, and a failover runs four or five of them.
func hookCommand(ctx context.Context, hookCmd string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return osutil.HiddenCommandContext(ctx, "cmd.exe", "/c", hookCmd)
	}
	return exec.CommandContext(ctx, "/bin/sh", "-c", hookCmd)
}

// hookCommandFor returns the command configured for event, or "" when that event has no
// hook -- which is also what an unknown event name yields, so a typo is inert rather than
// an error.
func hookCommandFor(h config.ClientHooksConfig, event string) string {
	switch event {
	case HookWarningReceived:
		return h.WarningReceived
	case HookStopping:
		return h.Stopping
	case HookStopped:
		return h.Stopped
	case HookStarting:
		return h.Starting
	case HookStarted:
		return h.Started
	default:
		return ""
	}
}

// SetHooks records the user's lifecycle hook commands on the engine, which is what the
// session loop and the shutdown-warning path reach for when a transition happens. Calling it
// with a zero ClientHooksConfig disables every hook.
func (e *InterceptorEngine) SetHooks(h config.ClientHooksConfig) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hooks = h
}

// RunHook fires the hook configured for event and blocks until it finishes or is bounded
// out, so the documented ordering (stopping before stopped, starting before started) is a
// property of the code rather than of goroutine scheduling.
//
// A hook that is not configured is a no-op: nothing is executed and no shell is spawned.
//
// A hook's exit status never changes what the client does. It is reported and discarded --
// a lifecycle hook observes a transition that has already been decided, and letting a user
// script veto a failover would leave the tunnel down with no way to recover it.
//
// The LFT_* environment is assembled here rather than at each call site, so every event
// gets the same set of variables. extra overrides the defaults for the values only the
// caller knows.
func (e *InterceptorEngine) RunHook(event string, extra map[string]string) {
	e.RunHookContext(context.Background(), event, extra)
}

// RunHookContext is RunHook for the session loop, whose hooks must give way to a stop (#2722):
// once ctx is done no hook starts, and one already running is ended. See ExecuteHookContext.
func (e *InterceptorEngine) RunHookContext(ctx context.Context, event string, extra map[string]string) {
	if ctx.Err() != nil {
		return
	}
	e.mu.RLock()
	hookCmd := hookCommandFor(e.hooks, event)
	env := map[string]string{
		"LFT_NODE_ID":           e.shutdownWarnNodeID,
		"LFT_SECONDS_REMAINING": strconv.Itoa(secondsUntil(e.shutdownWarnedAt)),
		"LFT_FAILOVER_REGION":   "",
		"LFT_SUBDOMAIN":         e.SubdomainAss,
	}
	runner := e.hookExec
	e.mu.RUnlock()

	if strings.TrimSpace(hookCmd) == "" {
		return
	}
	for k, v := range extra {
		env[k] = v
	}
	if runner == nil {
		runner = ExecuteHookContext
	}
	if err := runner(ctx, event, hookCmd, env); err != nil {
		// Recorded, not returned. The transition has already been decided, so there is
		// nothing here to abort -- but a hook that quietly fails every failover is worth
		// finding in error-<subdomain>.log next to the failover it belongs to.
		e.LogEvent("warn", "client_hook_failed", map[string]any{
			"hook_event": event,
			"error":      err.Error(),
		})
	}
}

// secondsUntil is the countdown to an announced gateway stop, floored at zero. Zero also
// means "nothing announced", since a hook cannot usefully act on a stop that is already due
// either way.
func secondsUntil(at int64) int {
	if at == 0 {
		return 0
	}
	if d := time.Until(time.Unix(at, 0)); d > 0 {
		return int(d.Seconds())
	}
	return 0
}
