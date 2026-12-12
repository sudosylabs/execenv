package isolated

import (
	"errors"
	"os"
)

// Recovery owns both the caller's inventory and the machine-wide monitor and
// link namespace. Keep the two locks for the same lifetime. Simulated launchers
// have no machine namespace and only acquire their own directory.
type hostLock struct{ inventory, machine *os.File }

func lockHost(dir string, launch launcher) (*hostLock, error) {
	local, err := prepareWorkDir(dir)
	if err != nil {
		return nil, err
	}
	l := &hostLock{inventory: local}
	if _, real := launch.(*processLauncher); real {
		l.machine, err = lockMachine(dir)
		if err != nil {
			_ = local.Close()
			return nil, err
		}
	}
	return l, nil
}

func (l *hostLock) Close() error {
	err := l.inventory.Close()
	if l.machine != nil {
		err = errors.Join(err, l.machine.Close())
	}
	return err
}
