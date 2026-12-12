//go:build !darwin && !linux

package agent

import (
	"os"
	"os/exec"
	"syscall"

	"github.com/sudosylabs/execenv"
)

var signals = map[execenv.Signal]syscall.Signal{
	execenv.SignalKill: syscall.SIGKILL,
}

func newSession(*exec.Cmd) {}

func signalSession(cmd *exec.Cmd, _ syscall.Signal) error {
	if cmd.Process != nil {
		return cmd.Process.Kill()
	}
	return os.ErrProcessDone
}
