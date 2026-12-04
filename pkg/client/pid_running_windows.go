//go:build windows

package client

import (
	"errors"
	"syscall"
)

const (
	// processQueryLimitedInformation is PROCESS_QUERY_LIMITED_INFORMATION: enough to read an exit
	// code, and granted for processes of other users and higher integrity, unlike
	// PROCESS_QUERY_INFORMATION.
	processQueryLimitedInformation = 0x1000
	// stillActive is STILL_ACTIVE, the exit code of a process that has not exited.
	stillActive = 259
)

// pidRunning reports whether pid is alive by opening the process and reading its exit code.
//
// It starts no process. It replaced a `tasklist` call that opened a console window every second
// from the tray, which has no console of its own since #2610 (#2644).
func pidRunning(pid int) bool {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid)) //nolint:gosec // pid > 0, checked by IsPIDRunning
	if err != nil {
		// The process exists but we may not query it, which tasklist would still have listed.
		return errors.Is(err, syscall.ERROR_ACCESS_DENIED)
	}
	defer syscall.CloseHandle(h) //nolint:errcheck // a read-only handle; nothing to recover
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}
