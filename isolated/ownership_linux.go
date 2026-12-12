package isolated

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func lockMachine(dir string) (*os.File, error) {
	return ownInventory("/run/execenv-machine.lock", dir)
}

// A crash drops the advisory lock but may leave a running monitor. A second
// directory cannot take over while the recorded inventory still owns grants.
func ownInventory(path, dir string) (file *os.File, result error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			_ = f.Close()
		}
	}()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("machine already owned: %w", err)
	}
	owner, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return nil, err
	}
	if len(owner) > 0 && string(owner) != dir {
		if len(owner) > 4096 || !filepath.IsAbs(string(owner)) {
			return nil, errors.New("invalid machine inventory")
		}
		entries, err := os.ReadDir(filepath.Join(string(owner), "grants"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if len(entries) > 0 {
			return nil, errors.New("another inventory holds grants: drain it before changing the work directory")
		}
	}
	if string(owner) != dir {
		if _, err = f.WriteAt([]byte(dir), 0); err != nil {
			return nil, err
		}
		if err = f.Truncate(int64(len(dir))); err != nil {
			return nil, err
		}
		if err = f.Sync(); err != nil {
			return nil, err
		}
	}
	return f, nil
}
