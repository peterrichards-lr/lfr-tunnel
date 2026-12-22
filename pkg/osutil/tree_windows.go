//go:build windows

package osutil

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"sync"

	"golang.org/x/sys/windows"
)

// TreeCmd runs a command whose whole process tree is ended when its context is (#2727).
//
// exec.CommandContext kills only the direct child. A hook runs as `cmd.exe /c <hook>`, so killing
// it left everything the script had started -- curl, a second script, a `start /b` job --
// running on, to finish its work later against a tunnel that had since moved or stopped.
//
// Only an ended command takes its tree with it. One that exits by itself leaves alone any
// background process it deliberately started: the job is never given
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, so closing it after the command exits ends nothing.
type TreeCmd struct {
	Cmd *exec.Cmd

	mu     sync.Mutex
	job    windows.Handle // 0 until the started command is in the job, and again once released
	waited bool           // the command has been waited for
}

// EndTreeOnCancel makes cmd, which must come from exec.CommandContext and not yet be started,
// end its whole process tree when its context is done, or when EndAllTrees is called. Run it with
// the returned TreeCmd's CombinedOutput, which puts the command in a job object as soon as it has started; a cancel
// terminates the job, ending every process in it.
//
// Known limit: a process the command starts before it is in the job escapes it. That window is
// the start of cmd.exe, before it has run anything of the hook's.
func EndTreeOnCancel(cmd *exec.Cmd) *TreeCmd {
	t := &TreeCmd{Cmd: cmd}
	cmd.Cancel = t.end
	return t
}

func (t *TreeCmd) end() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.waited || t.Cmd.Process == nil {
		return os.ErrProcessDone
	}
	if t.job != 0 {
		err := windows.TerminateJobObject(t.job, 1)
		if err == nil {
			return nil // the command was in the job, so it is ended with the rest
		}
		slog.Debug("could not end the command's job", "error", err)
	}
	// What ending does without a job: none could be made, the cancel came before the command was
	// put in it, or terminating it failed. It ends the command itself.
	return t.Cmd.Process.Kill()
}

// CombinedOutput runs the command and returns its combined stdout and stderr, like
// exec.Cmd.CombinedOutput.
func (t *TreeCmd) CombinedOutput() ([]byte, error) {
	if t.Cmd.Stdout != nil || t.Cmd.Stderr != nil {
		return nil, errors.New("osutil: Stdout or Stderr already set")
	}
	var b bytes.Buffer
	t.Cmd.Stdout, t.Cmd.Stderr = &b, &b
	if err := t.start(); err != nil {
		return nil, err
	}
	trackTree(t)
	err := t.Cmd.Wait()
	t.release()
	untrackTree(t)
	return b.Bytes(), err
}

// start starts the command and puts it in a new job object. Failing to make or join the job is
// not an error: the command then runs as exec.CommandContext would run it, and a cancel ends only
// the command itself.
func (t *TreeCmd) start() error {
	job, jobErr := windows.CreateJobObject(nil, nil)
	if err := t.Cmd.Start(); err != nil {
		if jobErr == nil {
			closeHandle(job)
		}
		return err
	}
	if jobErr != nil {
		return nil
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(t.Cmd.Process.Pid))
	if err != nil {
		closeHandle(job)
		return nil
	}
	err = windows.AssignProcessToJobObject(job, proc)
	closeHandle(proc)
	if err != nil {
		closeHandle(job)
		return nil
	}
	t.mu.Lock()
	t.job = job
	t.mu.Unlock()
	return nil
}

// release closes the job once the command has been waited for. Processes still in it keep
// running: only a cancel ends them.
func (t *TreeCmd) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.waited = true
	if t.job != 0 {
		closeHandle(t.job)
		t.job = 0
	}
}

// closeHandle closes h. One that will not close is leaked, which nothing here can put right.
func closeHandle(h windows.Handle) {
	if err := windows.CloseHandle(h); err != nil {
		slog.Debug("could not close a handle", "error", err)
	}
}
