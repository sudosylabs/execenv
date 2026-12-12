//go:build linux

package isolated

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"golang.org/x/sys/unix"
)

func TestProcessSuspensionAcknowledgement(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	pid := cmd.Process.Pid
	start, ok := procStart(pid)
	if !ok {
		t.Fatal("cannot read child identity")
	}
	if err := signalProcess(ctx, pid, start, true); err != nil {
		t.Fatal(err)
	}
	if stopped, err := processState(pid, true); err != nil || !stopped {
		t.Fatalf("not stopped: %v %v", stopped, err)
	}
	if err := signalProcess(ctx, pid, start, false); err != nil {
		t.Fatal(err)
	}
	if running, err := processState(pid, false); err != nil || !running {
		t.Fatalf("not resumed: %v %v", running, err)
	}
	if err := signalProcess(ctx, 0, 0, true); !errors.Is(err, execenv.ErrUnavailable) {
		t.Fatalf("missing process acknowledged: %v", err)
	}
}

func TestStopAcknowledgesReapedProcess(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	start, _ := procStart(cmd.Process.Pid)
	p := &processInstance{pid: cmd.Process.Pid, start: start, done: done}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("destruction acknowledged before exit")
	}
	if err := p.Stop(ctx); err != nil {
		t.Fatalf("stop replay: %v", err)
	}
}

// A process that is not this host's child is still watched to its exit,
// and a reused pid is never taken for it.
func TestWatchExitFollowsAProcessByStartTime(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	pid := cmd.Process.Pid
	start, ok := procStart(pid)
	if !ok {
		t.Fatal("no start time")
	}
	if wrong := watchExit(pid, start+1); !isClosed(wrong) {
		t.Fatal("a different start time was taken for the same process")
	}
	done := watchExit(pid, start)
	if isClosed(done) {
		t.Fatal("running process reported exited")
	}
	_ = cmd.Process.Kill()
	<-reaped
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("exit not observed")
	}
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	case <-time.After(50 * time.Millisecond):
		return false
	}
}

func TestVerifiedPIDRefusesChangedIdentity(t *testing.T) {
	pid := os.Getpid()
	start, ok := procStart(pid)
	if !ok {
		t.Fatal("cannot read test process identity")
	}
	called := false
	fd, err := openVerifiedPID(pid, start, func(int) (uint64, error) {
		called = true
		return start + 1, nil
	})
	if fd != -1 || !errors.Is(err, os.ErrProcessDone) || !called {
		t.Fatalf("changed process identity returned fd=%d err=%v", fd, err)
	}
}

func TestObservationFailureDoesNotProveDeath(t *testing.T) {
	pid := os.Getpid()
	start, err := processStart(pid)
	if err != nil {
		t.Fatal(err)
	}
	for _, cause := range []error{unix.EACCES, unix.EIO, unix.EMFILE} {
		fd, err := openVerifiedPID(pid, start, func(int) (uint64, error) { return 0, cause })
		if fd != -1 || !errors.Is(err, cause) || gone(err) {
			t.Fatalf("indeterminate identity: %v", err)
		}
	}
	for _, event := range []int16{unix.POLLERR, unix.POLLNVAL, unix.POLLHUP, 0, unix.POLLIN} {
		dead := pollDeath(0, func(p []unix.PollFd, _ int) (int, error) { p[0].Revents = event; return 1, nil })
		if dead != (event == unix.POLLIN) {
			t.Errorf("event %d: dead=%v", event, dead)
		}
	}
	if pollDeath(0, func([]unix.PollFd, int) (int, error) { return -1, unix.EIO }) {
		t.Fatal("poll error treated as exit")
	}
	fd, err := openVerifiedPID(pid, start, processStart)
	if err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(fd)
}
