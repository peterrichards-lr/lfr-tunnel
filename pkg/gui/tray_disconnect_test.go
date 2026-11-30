package gui

import (
	"strings"
	"testing"

	"lfr-tunnel/pkg/client"
)

// #2621: Disconnect stops the tunnel with `-stop`, and -stop closes the tray (#2128). Without the
// mark, the tray's own Disconnect closed the tray.
func TestDisconnectMarksItsStopToKeepTheTray(t *testing.T) {
	cmd := trayStopCommand("/path/lfr-tunnel", "mine")

	if got := strings.Join(cmd.Args[1:], " "); got != "-stop -subdomain mine" {
		t.Errorf("Disconnect runs %q, want -stop -subdomain mine", got)
	}
	marked := false
	for _, kv := range cmd.Env {
		if kv == client.StopKeepsTrayEnv+"=1" {
			marked = true
		}
	}
	if !marked {
		t.Errorf("Disconnect's -stop is not marked with %s=1, so it closes the tray that ran it", client.StopKeepsTrayEnv)
	}
}
