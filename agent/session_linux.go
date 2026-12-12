package agent

import (
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func sessionPIDs() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, ent := range entries {
		if pid, err := strconv.Atoi(ent.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// Pin the identity before the final membership check so PID reuse cannot
// redirect a signal to an unrelated process.
func signalMember(pid, sid int, sig syscall.Signal) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	current, err := unix.Getsid(pid)
	if err != nil || current != sid {
		return err
	}
	return unix.PidfdSendSignal(fd, sig, nil, 0)
}
