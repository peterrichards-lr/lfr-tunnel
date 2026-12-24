//go:build !windows

package osutil

import (
	"log/slog"
	"sort"
	"syscall"
	"time"
)

// proc is one row of the process table, as listProcs reads it.
type proc struct {
	pid, ppid, pgid int
	// start is the process's start time, in a unit only listProcs knows. With pid it names one
	// process even after its pid is reused, so a kill meant for it cannot reach a stranger.
	start  int64
	zombie bool // exited but not yet reaped: dead, and a signal cannot reach it
}

type procKey struct {
	pid   int
	start int64
}

// sweepWindow is how long sweepTree keeps killing what survived the group SIGKILL, and
// sweepInterval how often it looks again. A tree that dies normally is gone at the first look.
var (
	sweepWindow   = 500 * time.Millisecond
	sweepInterval = 10 * time.Millisecond
)

// collectTree adds to known every live process in procs that belongs to the tree of group pgid,
// and drops from it every process that has died or whose pid now names another process (#2752).
//
// The tree is the group's live members plus their live descendants, followed through ppid, which
// also reaches a descendant that left the group (setsid). A descendant already orphaned when it is
// first seen has lost that link and is not found.
//
// Group members are trusted only while the group is known to exist: on the first listing, taken
// before the kill while the command is unreaped (trustGroup), or later while a process already in
// known is still in it. A group id is a pid, so once the group is gone a new process could lead a
// group with the same id.
func collectTree(procs []proc, pgid int, known map[procKey]struct{}, trustGroup bool) {
	live := make(map[procKey]proc, len(procs))
	for _, p := range procs {
		if !p.zombie {
			live[procKey{p.pid, p.start}] = p
		}
	}
	for k := range known {
		if _, ok := live[k]; !ok {
			delete(known, k)
		}
	}
	for k := range known {
		if live[k].pgid == pgid {
			trustGroup = true
			break
		}
	}
	if trustGroup {
		for k, p := range live {
			if p.pgid == pgid {
				known[k] = struct{}{}
			}
		}
	}
	// Descendants, to a fixpoint. A ppid can be matched by pid alone: a parent in known is alive
	// in this listing, so no other process holds its pid.
	for added := true; added; {
		added = false
		pids := make(map[int]struct{}, len(known))
		for k := range known {
			pids[k.pid] = struct{}{}
		}
		for k, p := range live {
			if _, in := known[k]; in {
				continue
			}
			if _, parent := pids[p.ppid]; parent {
				known[k] = struct{}{}
				added = true
			}
		}
	}
}

// sweepTree kills, one by one, every process of known (from collectTree before the group kill)
// that is still alive, and anything else it finds in the tree, until none is left or sweepWindow
// has passed (#2752). A group SIGKILL reaches only the group, and on a machine running an endpoint
// agent it was seen to leave a member alive. What is still alive at the end is logged.
func sweepTree(pgid int, known map[procKey]struct{}) {
	deadline := time.Now().Add(sweepWindow)
	for {
		for k := range known {
			if err := syscall.Kill(k.pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
				slog.Debug("could not end a process of a command's tree", "pid", k.pid, "error", err)
			}
		}
		time.Sleep(sweepInterval)
		procs, err := listProcs()
		if err != nil {
			slog.Debug("could not list processes to check a command's tree ended", "error", err)
			return
		}
		collectTree(procs, pgid, known, false)
		if len(known) == 0 {
			return
		}
		if time.Now().After(deadline) {
			pids := make([]int, 0, len(known))
			for k := range known {
				pids = append(pids, k.pid)
			}
			sort.Ints(pids)
			slog.Warn("processes a command started are still running after it was ended",
				"pids", pids, "group", pgid)
			return
		}
	}
}
