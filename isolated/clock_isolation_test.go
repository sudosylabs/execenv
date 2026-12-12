//go:build isolation && linux

package isolated

import (
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
)

func liveSuspend(t *testing.T, env execenv.Env, fence execenv.ProjectionFence) execenv.ProjectionFence {
	t.Helper()
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	e := env.(*environment)
	if ran, err := e.control.Suspend(t.Context(), func(done execenv.ControlReceipt) error { return e.suspend(t.Context(), done) }); !ran || err != nil {
		t.Fatalf("suspend: %v, %v", ran, err)
	}
	return fence
}

func liveResume(t *testing.T, env execenv.Env, fence execenv.ProjectionFence) execenv.ProjectionFence {
	t.Helper()
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
		t.Fatal(err)
	}
	return fence
}

// Measure a process started after resume. Adoption must reconstruct its
// absolute deadline from the guest timestamp after the host goes away.
func TestLiveDeadlineAfterSleepAndHostRestart(t *testing.T) {
	dir := t.TempDir()
	h := liveHost(t, 1, dir)
	t.Cleanup(func() { revokeAll(h) })
	spec := execenv.Spec{ID: "sleep-clock", Image: "default"}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := liveSuspend(t, env, runningFence(t, env))
	time.Sleep(6 * time.Second)
	fence = liveResume(t, env, fence)
	const timeout = 12 * time.Second
	const tolerance = 2 * time.Second
	start := time.Now()
	proc, err := env.Start(t.Context(), fence, execenv.ProcessSpec{Tag: "timer", Argv: []string{"sleep", "60"}, Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	if proc.Started.Before(start.Add(-tolerance)) || proc.Started.After(time.Now().Add(tolerance)) {
		t.Fatal("restored guest reported an out-of-date process start")
	}
	h.crash()
	h = liveHost(t, 1, dir)
	env, err = h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if env.Epoch() != fence.EnvironmentEpoch {
		t.Fatal("occupancy changed on adoption")
	}
	deadline := proc.Started.Add(timeout)
	for {
		current, err := env.Process(t.Context(), proc.Tag)
		if err != nil {
			t.Fatal(err)
		}
		if current.PID != proc.PID || !current.Started.Equal(proc.Started) {
			t.Fatal("process changed on adoption")
		}
		if !current.Running {
			if current.Ended.IsZero() || current.Ended.Sub(deadline).Abs() > tolerance || time.Now().Before(deadline.Add(-tolerance)) {
				t.Fatalf("adopted process missed its wall deadline by %v", current.Ended.Sub(deadline))
			}
			return
		}
		if time.Now().After(deadline.Add(tolerance)) {
			t.Fatal("adopted process exceeded its wall deadline")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
