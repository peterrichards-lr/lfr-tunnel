package osutil

import (
	"errors"
	"log/slog"
	"os"
	"sync"
)

// running is every TreeCmd between its start and the end of its Wait, so a shutdown can end
// them all (#2727). A tree leads a process group of its own on Unix, so Ctrl+C at the terminal
// no longer reaches it the way it reached a hook in the client's own group; and a hook run
// without a context the shutdown cancels (warning_received) would otherwise outlive the client.
var running = struct {
	sync.Mutex
	set map[*TreeCmd]struct{}
}{set: map[*TreeCmd]struct{}{}}

func trackTree(t *TreeCmd) {
	running.Lock()
	running.set[t] = struct{}{}
	running.Unlock()
}

func untrackTree(t *TreeCmd) {
	running.Lock()
	delete(running.set, t)
	running.Unlock()
}

// EndAllTrees ends the whole process tree of every TreeCmd still running, as a cancel of each
// would, and returns how many it ended. For a shutdown: call it before the process exits.
func EndAllTrees() int {
	running.Lock()
	trees := make([]*TreeCmd, 0, len(running.set))
	for t := range running.set {
		trees = append(trees, t)
	}
	running.Unlock()
	for _, t := range trees {
		if err := t.end(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			slog.Debug("could not end a command's process tree", "error", err)
		}
	}
	return len(trees)
}
