package client

import (
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"testing"
)

// The tray asks IsPIDRunning every second. On Windows the tray has no console (#2610), so any
// console program the check starts opens a window on every poll -- which is what `tasklist` did
// (#2644). The check must ask the OS directly, so neither file behind it may import os/exec.
// A source check because the window itself cannot be observed from a test.
func TestIsPIDRunningStartsNoProcess(t *testing.T) {
	for _, file := range []string{"state.go", "pid_running_windows.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parsing %s: %v", file, err)
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("%s: unquoting import %s: %v", file, imp.Path.Value, err)
			}
			if p == "os/exec" {
				t.Errorf("%s imports os/exec: IsPIDRunning must not start a process, or the "+
					"Windows tray flashes a console window every second (#2644)", file)
			}
		}
	}
}

func TestIsPIDRunningSeesThisProcess(t *testing.T) {
	if !IsPIDRunning(os.Getpid()) {
		t.Errorf("IsPIDRunning(own pid %d) = false, want true", os.Getpid())
	}
}

func TestIsPIDRunningIsFalseForAnExitedProcess(t *testing.T) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "exit 0")
	} else {
		cmd = exec.Command("true")
	}
	if err := cmd.Run(); err != nil {
		t.Skipf("cannot start a short-lived child here: %v", err)
	}
	pid := cmd.Process.Pid
	if IsPIDRunning(pid) {
		t.Errorf("IsPIDRunning(%d) = true for a process that has exited and been waited for", pid)
	}
}
