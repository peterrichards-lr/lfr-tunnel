//go:build !windows

package osutil

import (
	"context"
	"os/exec"
)

// BackgroundCommand creates an exec.Cmd. On Unix, no special flags are needed.
func BackgroundCommand(name string, arg ...string) *exec.Cmd {
	return exec.Command(name, arg...)
}

// HiddenCommand creates an exec.Cmd. Only Windows has a console window to hide.
func HiddenCommand(name string, arg ...string) *exec.Cmd {
	return exec.Command(name, arg...)
}

// HiddenCommandContext creates an exec.Cmd bound to ctx. Only Windows has a console window to hide.
func HiddenCommandContext(ctx context.Context, name string, arg ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, arg...)
}
