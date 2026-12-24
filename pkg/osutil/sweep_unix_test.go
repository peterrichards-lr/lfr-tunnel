//go:build !windows

package osutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

func keys(m map[procKey]struct{}) []int {
	pids := make([]int, 0, len(m))
	for k := range m {
		pids = append(pids, k.pid)
	}
	sort.Ints(pids)
	return pids
}

func equalPids(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// The first listing, taken before the kill, finds the group and every descendant, including one
// that left the group and a grandchild of it, and nothing else (#2752).
func TestCollectTree_FindsTheGroupAndDescendantsThatLeftIt(t *testing.T) {
	procs := []proc{
		{pid: 100, ppid: 1, pgid: 100, start: 1},   // the command: leads group 100
		{pid: 101, ppid: 100, pgid: 100, start: 2}, // a child in the group
		{pid: 102, ppid: 100, pgid: 102, start: 3}, // a child that left it (setsid)
		{pid: 103, ppid: 102, pgid: 102, start: 4}, // its child
		{pid: 104, ppid: 1, pgid: 100, start: 5},   // in the group, orphaned already
		{pid: 200, ppid: 1, pgid: 200, start: 6},   // unrelated
		{pid: 201, ppid: 200, pgid: 200, start: 7}, // unrelated
	}
	known := map[procKey]struct{}{}
	collectTree(procs, 100, known, true)
	if got, want := keys(known), []int{100, 101, 102, 103, 104}; !equalPids(got, want) {
		t.Fatalf("tree = %v, want %v", got, want)
	}
}

// A dead process, and a zombie, leave the tree: neither can be signalled, and a pid that has been
// reused must not be killed for the process that used to hold it.
func TestCollectTree_DropsTheDeadZombiesAndReusedPids(t *testing.T) {
	known := map[procKey]struct{}{
		{100, 1}: {}, // the command: now a zombie
		{102, 3}: {}, // left the group: its pid now names another process
		{103, 4}: {}, // gone
		{105, 8}: {}, // still alive, outside the group
	}
	procs := []proc{
		{pid: 100, ppid: 1, pgid: 100, start: 1, zombie: true},
		{pid: 102, ppid: 1, pgid: 102, start: 99},
		{pid: 105, ppid: 1, pgid: 105, start: 8},
	}
	collectTree(procs, 100, known, false)
	if got, want := keys(known), []int{105}; !equalPids(got, want) {
		t.Fatalf("tree = %v, want %v", got, want)
	}
	if _, ok := known[procKey{105, 8}]; !ok {
		t.Fatalf("the survivor's key changed: %v", known)
	}
}

// After the kill, a process found in the group is taken as part of the tree only while the group
// is known to still exist; otherwise its id could have been handed to a new group.
func TestCollectTree_TrustsTheGroupOnlyWhileAKnownMemberIsInIt(t *testing.T) {
	newcomer := proc{pid: 110, ppid: 1, pgid: 100, start: 20}

	t.Run("a known member is still in the group", func(t *testing.T) {
		known := map[procKey]struct{}{{101, 2}: {}}
		collectTree([]proc{{pid: 101, ppid: 1, pgid: 100, start: 2}, newcomer}, 100, known, false)
		if got, want := keys(known), []int{101, 110}; !equalPids(got, want) {
			t.Fatalf("tree = %v, want %v", got, want)
		}
	})
	t.Run("no known member is in the group", func(t *testing.T) {
		known := map[procKey]struct{}{{102, 3}: {}}
		collectTree([]proc{{pid: 102, ppid: 1, pgid: 102, start: 3}, newcomer}, 100, known, false)
		if got, want := keys(known), []int{102}; !equalPids(got, want) {
			t.Fatalf("tree = %v, want %v: a group with the same id was taken for the command's", got, want)
		}
	})
}

// listProcs reads this test process's own row correctly, on whichever platform it runs.
func TestListProcs_ReadsThisProcess(t *testing.T) {
	procs, err := listProcs()
	if err != nil {
		t.Fatalf("listProcs: %v", err)
	}
	var me *proc
	for i := range procs {
		if procs[i].pid == os.Getpid() {
			me = &procs[i]
		}
	}
	if me == nil {
		t.Fatalf("pid %d not among %d processes", os.Getpid(), len(procs))
	}
	if me.ppid != os.Getppid() || me.pgid != syscall.Getpgrp() || me.zombie {
		t.Fatalf("read %+v, want ppid %d pgid %d, not a zombie", *me, os.Getppid(), syscall.Getpgrp())
	}
	if me.start == 0 {
		t.Fatalf("read no start time: %+v", *me)
	}
}

// Ending a command ends a process it started that left its process group, which the group SIGKILL
// alone cannot reach (#2752).
func TestEndTree_EndsADescendantThatLeftTheGroup(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl is needed to call setsid")
	}
	dir := t.TempDir()
	// The child calls setsid, records its new group, and two seconds later does its "work".
	child := `perl -MPOSIX -e 'setsid() or die "setsid: $!"; ` +
		`open(my $f, ">", "started") or die; print $f getpgrp(); close $f; ` +
		`sleep 2; open($f, ">", "ran") or die; close $f'`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The shell records its own pid, the command's group id: cmd.Process is written by Start on
	// another goroutine, so reading it here would race.
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "echo $$ > leader; "+child+" & sleep 30")
	cmd.Dir = dir
	tree := EndTreeOnCancel(cmd)
	done := make(chan error, 1)
	go func() {
		_, err := tree.CombinedOutput()
		done <- err
	}()

	started := filepath.Join(dir, "started")
	var pgid string
	for deadline := time.Now().Add(10 * time.Second); ; {
		if b, err := os.ReadFile(started); err == nil && len(b) > 0 {
			pgid = strings.TrimSpace(string(b))
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	leader, err := os.ReadFile(filepath.Join(dir, "leader"))
	if err != nil {
		t.Fatalf("the command did not record its pid: %v", err)
	}
	if pgid == strings.TrimSpace(string(leader)) {
		t.Fatalf("the child is still in the command's group %s, so this proves nothing", pgid)
	}

	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the command reported success: it was never ended, so this proves nothing")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command was not ended")
	}
	time.Sleep(3 * time.Second)
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatalf("the command was ended, but its child in group %s ran on and did its work", pgid)
	}
}

// A client stop ends a hook twice: through its cancelled context and through EndAllTrees. The
// second must do nothing, because by then the group id may name somebody else's group (#2752).
func TestEndTree_SecondEndDoesNothing(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "sleep 30")
	tree := EndTreeOnCancel(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cmd.Wait(); err == nil {
			t.Error("the command was never ended")
		}
	}()
	if err := tree.end(); err != nil {
		t.Fatalf("first end: %v", err)
	}
	// The command is ended but not reaped, so its group still exists; without the guard the
	// second end signals it again (nil on Linux, EPERM on macOS) rather than reporting it done.
	if err := tree.end(); err != os.ErrProcessDone {
		t.Fatalf("second end = %v, want os.ErrProcessDone", err)
	}
}
