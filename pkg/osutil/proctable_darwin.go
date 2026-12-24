//go:build darwin

package osutil

import "golang.org/x/sys/unix"

// szomb is SZOMB from <sys/proc.h>: the process has exited and waits to be reaped.
const szomb = 5

// listProcs reads the whole process table.
func listProcs() ([]proc, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	procs := make([]proc, 0, len(kps))
	for i := range kps {
		kp := &kps[i]
		procs = append(procs, proc{
			pid:    int(kp.Proc.P_pid),
			ppid:   int(kp.Eproc.Ppid),
			pgid:   int(kp.Eproc.Pgid),
			start:  kp.Proc.P_starttime.Sec*1_000_000 + int64(kp.Proc.P_starttime.Usec),
			zombie: kp.Proc.P_stat == szomb,
		})
	}
	return procs, nil
}
