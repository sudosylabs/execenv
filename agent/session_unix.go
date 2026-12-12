//go:build darwin || linux

package agent

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"github.com/sudosylabs/execenv"
	"golang.org/x/sys/unix"
)

// signals are the ones a caller may send.
var signals = map[execenv.Signal]syscall.Signal{
	execenv.SignalInterrupt: syscall.SIGINT,
	execenv.SignalTerminate: syscall.SIGTERM,
	execenv.SignalKill:      syscall.SIGKILL,
	execenv.SignalHangup:    syscall.SIGHUP,
	execenv.SignalQuit:      syscall.SIGQUIT,
}

// newSession starts cmd as the leader of its own session.
func newSession(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

// signalSession snapshots all process groups in the command's session.
// Deliver to jobs first, while their session leader is still present.
func signalSession(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	leader := cmd.Process.Pid
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		return err
	}
	sid, err := unix.Getsid(leader)
	if err != nil {
		return err
	}
	if sid != leader {
		return execenv.ErrUnavailable
	}
	pids, err := sessionPIDs()
	if err != nil {
		return err
	}
	var failed error
	for _, pid := range pids {
		if pid <= 0 || pid == leader {
			continue
		}
		id, err := unix.Getsid(pid)
		if errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err == nil && id == sid {
			err = signalMember(pid, sid, sig)
		}
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			failed = err
		}
	}
	err = cmd.Process.Signal(sig)
	if failed != nil {
		return failed
	}
	return err
}
