//go:build isolation && linux

package isolated

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
)

// The monitor process's aggregate guest_time (field 43) counts ticks spent
// running virtual CPUs. It is readable even when guest I/O is frozen.
func guestTicks(pid int) (uint64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	line := string(data)
	end := strings.LastIndexByte(line, ')')
	fields := strings.Fields(line[end+1:])
	if end < 0 || len(fields) < 41 {
		return 0, errors.New("guest execution counter unavailable")
	}
	return strconv.ParseUint(fields[43-3], 10, 64)
}

func runningTicks(t *testing.T, pid int) {
	t.Helper()
	start, err := guestTicks(pid)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n, err := guestTicks(pid)
		if err != nil {
			t.Fatal(err)
		}
		if n > start {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("guest ticks did not advance under load")
}

func TestLiveFrozenSaveAndInterruptedRecoveryDoNotRunGuest(t *testing.T) {
	dir := t.TempDir()
	h := liveHost(t, 1, dir)
	t.Cleanup(func() { revokeAll(h) })
	spec := execenv.Spec{ID: "freeze-counter", Image: "default"}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	if _, err := env.Start(t.Context(), fence, execenv.ProcessSpec{Tag: "counter", Argv: []string{"sh", "-c", "while :; do :; done"}}); err != nil {
		t.Fatal(err)
	}
	e := env.(*environment)
	p := e.inst.(*processInstance)
	runningTicks(t, p.pid)
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	frozen, err := guestTicks(p.pid)
	if err != nil {
		t.Fatal(err)
	}
	check := func() error {
		after, err := guestTicks(p.pid)
		if err != nil {
			return err
		}
		if after != frozen {
			return fmt.Errorf("guest ran while frozen: %d to %d ticks", frozen, after)
		}
		return nil
	}
	// Interrupt between releasing the monitor's outer stop and requesting
	// the pair. Deliberately leave this interval long enough for many ticks.
	if err := p.signalMonitor(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if err := check(); err != nil {
		t.Fatal(err)
	}
	h.crash()
	h = liveHost(t, 1, dir)
	env, err = h.Ensure(t.Context(), spec)
	if err != nil || env.Epoch() != fence.EnvironmentEpoch {
		t.Fatalf("frozen adoption: %v", err)
	}
	e = env.(*environment)
	p = e.inst.(*processInstance)
	if err := check(); err != nil {
		t.Fatal(err)
	}
	// Check both edges of an actual save, before the monitor is reaped.
	var continued, stopped bool
	p.signal = func(ctx context.Context, pid int, start uint64, stop bool) error {
		if err := signalProcess(ctx, pid, start, stop); err != nil {
			return err
		}
		if stop {
			stopped = true
		} else {
			continued = true
			time.Sleep(500 * time.Millisecond)
		}
		return check()
	}
	if ran, err := e.control.Suspend(t.Context(), func(done execenv.ControlReceipt) error { return e.suspend(t.Context(), done) }); !ran || err != nil || !continued || !stopped {
		t.Fatalf("snapshot: ran %v continued %v stopped %v error %v", ran, continued, stopped, err)
	}
	liveResume(t, env, fence)
	runningTicks(t, e.inst.Machine().PID)
	if proc, err := env.Process(t.Context(), "counter"); err != nil || !proc.Running {
		t.Fatalf("counter after thaw: %v", err)
	}
}
