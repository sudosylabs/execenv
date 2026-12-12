package agent

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func sessionPIDs() ([]int, error) {
	entries, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(entries))
	for _, ent := range entries {
		pids = append(pids, int(ent.Proc.P_pid))
	}
	return pids, nil
}

func signalMember(pid, sid int, sig syscall.Signal) error {
	current, err := unix.Getsid(pid)
	if err != nil || current != sid {
		return err
	}
	return unix.Kill(pid, sig)
}
