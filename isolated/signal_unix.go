//go:build linux

package isolated

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sudosylabs/execenv"
	"golang.org/x/sys/unix"
)

// SIGSTOP applies to the entire thread group, including every execution
// thread. A successful signal send is not a suspension acknowledgement.
func signalProcess(ctx context.Context, pid int, start uint64, pause bool) error {
	fd, err := openVerifiedPID(pid, start, processStart)
	if err != nil {
		return errors.Join(execenv.ErrUnavailable, err)
	}
	defer unix.Close(fd)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	sig := unix.SIGCONT
	if pause {
		sig = unix.SIGSTOP
	}
	if err := unix.PidfdSendSignal(fd, sig, nil, 0); err != nil {
		return err
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if now, ok := procStart(pid); !ok || now != start {
			return execenv.ErrUnavailable
		}
		confirmed, err := processState(pid, pause)
		if err != nil {
			return execenv.ErrUnavailable
		}
		if confirmed {
			return unix.PidfdSendSignal(fd, 0, nil, 0)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func killProcess(pid int, start uint64) error {
	fd, err := openVerifiedPID(pid, start, processStart)
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}

func processState(pid int, stopped bool) (bool, error) {
	dir := fmt.Sprintf("/proc/%d/task", pid)
	threads, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if len(threads) == 0 {
		return false, execenv.ErrUnavailable
	}
	for _, thread := range threads {
		body, err := os.ReadFile(filepath.Join(dir, thread.Name(), "stat"))
		if err != nil {
			return false, err
		}
		// The comm field may contain spaces and parentheses.
		end := strings.LastIndexByte(string(body), ')')
		if end < 0 || end+2 >= len(body) {
			return false, execenv.ErrUnavailable
		}
		state := body[end+2]
		if state == 'Z' || state == 'X' {
			return false, execenv.ErrUnavailable
		}
		if (state == 'T' || state == 't') != stopped {
			return false, nil
		}
	}
	return true, nil
}
