//go:build !windows

package osutil

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// TreeCmd runs a command whose whole process tree is ended when its context is (#2727).
//
// exec.CommandContext kills only the direct child. A hook runs as `/bin/sh -c <hook>`, so killing
// it left everything the script had started -- curl, a second script, a backgrounded job --
// running on, to finish its work later against a tunnel that had since moved or stopped.
//
// Only an ended command takes its tree with it. One that exits by itself leaves alone any
// background process it deliberately started -- short of a cancel that lands in the instant
// between the command exiting and its Wait returning, which exec.Cmd still delivers.
type TreeCmd struct {
	Cmd *exec.Cmd

	mu     sync.Mutex
	waited bool // the command has been waited for: its pid, and so its group id, may be reused
	// ended is set by the first end. A client stop ends a hook twice, through its cancelled context
	// and through EndAllTrees, and by the second the command may be reaped and its group gone, so
	// the group id would name whatever process holds that pid now (#2752).
	ended bool
}

// EndTreeOnCancel makes cmd, which must come from exec.CommandContext and not yet be started,
// end its whole process tree when its context is done, or when EndAllTrees is called. Run it with
// the returned TreeCmd's CombinedOutput.
//
// On Unix the command leads a process group of its own, and ending it sends SIGKILL to the group.
// The processes of the tree are listed first and checked afterwards, and any still alive are
// killed one by one (#2752): a descendant that left the group (setsid, or a shell's own job
// control) is ended too, as long as every process between it and the group was alive when the
// list was taken. What is still alive after half a second is logged as a warning with its pids.
//
// A side effect of the group: the command is no longer in the terminal's foreground group, so
// Ctrl+C at the terminal does not reach it directly (the caller's cancel or EndAllTrees does),
// and if it opens /dev/tty to prompt it is stopped by SIGTTIN until it is ended.
func EndTreeOnCancel(cmd *exec.Cmd) *TreeCmd {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	t := &TreeCmd{Cmd: cmd}
	cmd.Cancel = t.end
	return t
}

func (t *TreeCmd) end() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.waited || t.ended || t.Cmd.Process == nil {
		return os.ErrProcessDone
	}
	t.ended = true
	// Setpgid with Pgid 0 makes the group id the child's pid. The group outlives its leader
	// while any member is alive, so this reaches the children of a shell that already exited.
	pgid := t.Cmd.Process.Pid
	// The tree is listed before the kill: afterwards, a descendant outside the group whose parent
	// was killed has been re-parented and can no longer be traced to it.
	tree := map[procKey]struct{}{}
	procs, listErr := listProcs()
	if listErr == nil {
		collectTree(procs, pgid, tree, true)
	} else {
		slog.Debug("could not list processes before ending a command's tree", "error", listErr)
	}
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if len(tree) > 0 {
		sweepTree(pgid, tree)
	}
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// CombinedOutput runs the command and returns its combined stdout and stderr, like
// exec.Cmd.CombinedOutput.
func (t *TreeCmd) CombinedOutput() ([]byte, error) {
	if t.Cmd.Stdout != nil || t.Cmd.Stderr != nil {
		return nil, errors.New("osutil: Stdout or Stderr already set")
	}
	var b bytes.Buffer
	t.Cmd.Stdout, t.Cmd.Stderr = &b, &b
	if err := t.Cmd.Start(); err != nil {
		return nil, err
	}
	trackTree(t)
	err := t.Cmd.Wait()
	t.mu.Lock()
	t.waited = true
	t.mu.Unlock()
	untrackTree(t)
	return b.Bytes(), err
}
