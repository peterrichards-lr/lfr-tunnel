//go:build windows

package osutil

import (
	"context"
	"strings"
	"syscall"
	"testing"
)

// #2610: a background child must not stay attached to the console it was started from, or closing
// that window ends it.
func TestBackgroundCommandDetachesFromTheConsole(t *testing.T) {
	cmd := BackgroundCommand("lfr-tunnel.exe", "-ports", "8080")
	if cmd.SysProcAttr == nil {
		t.Fatal("no SysProcAttr: the child inherits the console")
	}
	flags := cmd.SysProcAttr.CreationFlags
	if flags&DetachedProcess == 0 {
		t.Errorf("CreationFlags %#x lack DETACHED_PROCESS: closing the terminal would end the child", flags)
	}
	if flags&syscall.CREATE_NEW_PROCESS_GROUP == 0 {
		t.Errorf("CreationFlags %#x lack CREATE_NEW_PROCESS_GROUP: a Ctrl+C in the parent's console would reach the child", flags)
	}
	found := false
	for _, kv := range cmd.Env {
		if kv == DetachedChildEnv+"=1" {
			found = true
		}
	}
	if !found {
		t.Errorf("the child is not marked with %s=1, so a detached tray would re-launch itself again", DetachedChildEnv)
	}
}

func TestHiddenCommandCreatesNoWindow(t *testing.T) {
	cmd := HiddenCommand("clip")
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&CreateNoWindow == 0 {
		t.Fatal("HiddenCommand must set CREATE_NO_WINDOW")
	}
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, DetachedChildEnv+"=") {
			t.Error("HiddenCommand must not mark its child as a detached client")
		}
	}
}

// #2674: the context-bound variant must hide the window too -- it is what lifecycle hooks use.
func TestHiddenCommandContextCreatesNoWindow(t *testing.T) {
	cmd := HiddenCommandContext(context.Background(), "cmd.exe", "/c", "echo")
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&CreateNoWindow == 0 {
		t.Fatal("HiddenCommandContext must set CREATE_NO_WINDOW")
	}
	if cmd.Cancel == nil {
		t.Error("HiddenCommandContext is not bound to its context: a hook could not be killed on its deadline")
	}
}
