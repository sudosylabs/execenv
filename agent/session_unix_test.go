//go:build darwin || linux

package agent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"golang.org/x/sys/unix"
)

func TestSignalSessionReachesForegroundAndBackgroundJobs(t *testing.T) {
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("job-control shell unavailable")
	}
	dir := t.TempDir()
	script := []byte(`trap 'echo received > "$1.got"; exit 0' TERM
trap '' HUP
echo $$ > "$1.pid"
for i in $(seq 1 200); do sleep 0.05; done
`)
	if err := os.WriteFile(filepath.Join(dir, "job"), script, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(shell, "--noprofile", "--norc", "-c", `set -m
trap ':' TERM
/bin/sh job background &
/bin/sh job foreground
wait
`)
	cmd.Dir = dir
	pty, err := startPTY(cmd, execenv.Window{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = signalSession(cmd, syscall.SIGKILL)
		_ = pty.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	read := func(name string) string {
		t.Helper()
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
			if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil && len(data) > 0 {
				return strings.TrimSpace(string(data))
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", name)
		return ""
	}
	groups := map[int]bool{cmd.Process.Pid: true}
	for _, job := range []string{"foreground", "background"} {
		pid, err := strconv.Atoi(read(job + ".pid"))
		if err != nil {
			t.Fatal(err)
		}
		group, err := unix.Getpgid(pid)
		if err != nil || groups[group] {
			t.Fatalf("job %s group %d, %v", job, group, err)
		}
		groups[group] = true
	}
	if err := signalSession(cmd, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for _, job := range []string{"foreground", "background"} {
		if read(job+".got") != "received" {
			t.Fatalf("signal missing for %s", job)
		}
	}
}

func TestSignalSessionReturnsDeliveryFailure(t *testing.T) {
	if err := signalSession(new(exec.Cmd), syscall.SIGTERM); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("unstarted session: %v", err)
	}
}
