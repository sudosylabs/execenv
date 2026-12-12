//go:build linux

package isolated

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// procStart is a process's start time in clock ticks since boot, from
// /proc. With the pid it names one process for good: a pid reused by
// another process has another start time.
func procStart(pid int) (uint64, bool) {
	start, err := processStart(pid)
	return start, err == nil
}

func processStart(pid int) (uint64, error) {
	body, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, os.ErrNotExist) {
		// An unavailable proc mount alone cannot authorize reclamation.
		if dead, probeErr := exitedGroup(pid); dead {
			return 0, os.ErrProcessDone
		} else if probeErr != nil {
			return 0, probeErr
		}
		return 0, unix.EIO
	}
	if err != nil {
		return 0, err
	}
	// The comm field may contain spaces and parentheses.
	end := strings.LastIndexByte(string(body), ')')
	if end < 0 {
		return 0, unix.EIO
	}
	fields := strings.Fields(string(body[end+1:]))
	// fields[0] is the state (field 3); the start time is field 22.
	if len(fields) < 20 {
		return 0, unix.EIO
	}
	if fields[0] == "Z" || fields[0] == "X" {
		// A zombie leader can still have executing siblings. Only a
		// process-wide pidfd reports the last thread's exit.
		dead, err := exitedGroup(pid)
		if err != nil {
			return 0, err
		}
		if dead {
			return 0, os.ErrProcessDone
		}
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	return start, err
}

func exitedGroup(pid int) (bool, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if gone(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 0)
	if err != nil {
		return false, err
	}
	if fds[0].Revents&(unix.POLLNVAL|unix.POLLERR) != 0 {
		return false, unix.EIO
	}
	return n > 0 && fds[0].Revents&unix.POLLIN != 0, nil
}

// openVerifiedPID pins a kernel identity and then verifies it names the
// recorded process. A vanished or different incarnation cannot be signaled.
func openVerifiedPID(pid int, start uint64, current func(int) (uint64, error)) (int, error) {
	if pid <= 0 || start == 0 {
		return -1, unix.EINVAL
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return -1, err
	}
	actual, err := current(pid)
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if actual != start {
		_ = unix.Close(fd)
		return -1, os.ErrProcessDone
	}
	return fd, nil
}

// watchExit closes once the process pid that started at start has exited.
// It is how a restarted host learns that an adopted machine, no longer its
// child, has ended.
func watchExit(pid int, start uint64) <-chan struct{} {
	done := make(chan struct{})
	fd, err := openVerifiedPID(pid, start, processStart)
	if gone(err) {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		for {
			if err == nil {
				dead := pollDeath(fd, unix.Poll)
				_ = unix.Close(fd)
				if dead {
					return
				}
			}
			// An unreadable identity or an invalid poll is not an exit.
			// Keep the reservation until /proc or a fresh pidfd proves death.
			time.Sleep(250 * time.Millisecond)
			observed, readErr := processStart(pid)
			if gone(readErr) || (readErr == nil && observed != start) {
				return
			}
			fd, err = openVerifiedPID(pid, start, processStart)
			if gone(err) {
				return
			}
		}
	}()
	return done
}
func gone(err error) bool { return errors.Is(err, os.ErrProcessDone) || errors.Is(err, unix.ESRCH) }

func pollDeath(fd int, poll func([]unix.PollFd, int) (int, error)) bool {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		n, err := poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil && n > 0 && fds[0].Revents&unix.POLLIN != 0 && fds[0].Revents&(unix.POLLNVAL|unix.POLLERR) == 0
	}
}
