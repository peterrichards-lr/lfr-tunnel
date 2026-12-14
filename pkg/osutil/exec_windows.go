//go:build windows

package osutil

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// Process creation flags (winbase.h). Not all are exported by package syscall.
const (
	// DetachedProcess starts the process with no console at all.
	DetachedProcess = 0x00000008
	// CreateNoWindow runs a console program without creating a console window for it.
	CreateNoWindow = 0x08000000
)

// BackgroundCommand starts a process that outlives the console it was started from (#2610).
//
// It used to set only HideWindow. A console program started from a console inherits that
// console unless told otherwise, and when the console closes Windows ends every process attached
// to it -- so a `-background` tunnel, and a tray started with `-gui -background`, died with the
// PowerShell window they were started from.
//
// DETACHED_PROCESS gives the child no console; CREATE_NEW_PROCESS_GROUP keeps a Ctrl+C typed in
// the parent's console from reaching it. The child writes to its log file, never a console.
func BackgroundCommand(name string, arg ...string) *exec.Cmd {
	cmd := exec.Command(name, arg...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | DetachedProcess,
	}
	cmd.Env = append(os.Environ(), DetachedChildEnv+"=1")
	return cmd
}

// HiddenCommand runs a short-lived console program without a console window. A detached process
// (the tray) has no console of its own, so a console program it starts -- `lfr-tunnel -stop`,
// `clip` -- would otherwise flash a new window open.
func HiddenCommand(name string, arg ...string) *exec.Cmd {
	cmd := exec.Command(name, arg...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: CreateNoWindow}
	return cmd
}

// HiddenCommandContext is HiddenCommand bound to ctx, for a console program that must be killed on
// a deadline: the client's lifecycle hooks (#2674). A background client has no console, so each
// `cmd.exe /c <hook>` it started opened a window of its own -- four or five flashing open on every
// failover.
func HiddenCommandContext(ctx context.Context, name string, arg ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, arg...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: CreateNoWindow}
	return cmd
}
