//go:build linux

package osutil

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
)

// listProcs reads the whole process table from /proc.
func listProcs() ([]proc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	procs := make([]proc, 0, len(entries))
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // not a process
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // exited since the directory was read
		}
		p, err := parseProcStat(pid, b)
		if err != nil {
			continue // one unreadable row must not cost the whole sweep
		}
		procs = append(procs, p)
	}
	return procs, nil
}

// parseProcStat reads one /proc/<pid>/stat. The command name, in parentheses, may itself hold
// spaces and parentheses, so the fields are counted from the last ')'.
func parseProcStat(pid int, b []byte) (proc, error) {
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return proc{}, fmt.Errorf("/proc/%d/stat: no command name", pid)
	}
	// After the name: state(3) ppid(4) pgrp(5) ... starttime(22), numbered as in proc(5).
	f := bytes.Fields(b[i+1:])
	if len(f) < 20 {
		return proc{}, fmt.Errorf("/proc/%d/stat: %d fields after the name", pid, len(f))
	}
	ppid, err1 := strconv.Atoi(string(f[1]))
	pgid, err2 := strconv.Atoi(string(f[2]))
	start, err3 := strconv.ParseInt(string(f[19]), 10, 64)
	if err := errors.Join(err1, err2, err3); err != nil {
		return proc{}, fmt.Errorf("/proc/%d/stat: %w", pid, err)
	}
	state := string(f[0])
	return proc{pid: pid, ppid: ppid, pgid: pgid, start: start, zombie: state == "Z" || state == "X"}, nil
}
