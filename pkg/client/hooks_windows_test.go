//go:build windows

package client

import (
	"context"
	"testing"

	"lfr-tunnel/pkg/osutil"
)

// #2674: a background client has no console, so a hook started without CREATE_NO_WINDOW opened a
// console window of its own -- four or five flashing open on every failover.
func TestHookCommandCreatesNoWindow(t *testing.T) {
	cmd := hookCommand(context.Background(), "echo hook")
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&osutil.CreateNoWindow == 0 {
		t.Fatal("a hook must run with CREATE_NO_WINDOW, or a background client flashes a console window for it")
	}
	if cmd.Cancel == nil {
		t.Error("the hook command is not bound to its context, so the 15s hook timeout could not kill it")
	}
}
