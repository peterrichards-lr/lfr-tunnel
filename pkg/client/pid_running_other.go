//go:build !windows

package client

import (
	"os"
	"syscall"
)

// pidRunning reports whether pid is alive by sending it signal 0, which checks without
// delivering anything.
func pidRunning(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}
