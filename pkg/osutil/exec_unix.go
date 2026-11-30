//go:build !windows

package osutil

import (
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
