package isolated

import (
	"errors"
	"testing"
	"time"

	"github.com/sudosylabs/execenv/internal/lifetime"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/faulttest"
)

func TestContainUnconfirmedThaw(t *testing.T) {
	for _, phase := range []string{"before rename", "after rename", "pause failed"} {
		t.Run(phase, func(t *testing.T) {
			l := &recordingLauncher{}
			h := testHost(t, func() error { return nil }, l)
			v, err := h.Ensure(t.Context(), execenv.Spec{ID: "kept", Image: "default"})
			if err != nil {
				t.Fatal(err)
			}
			f := runningFence(t, v)
			f.FenceRevision++
			if _, err := v.Control(t.Context(), execenv.ControlRequest{Fence: f, State: execenv.ControlFrozen}); err != nil {
				t.Fatal(err)
			}
			e := v.(*environment)
			inst := l.instance(v.ID())
			if phase == "pause failed" {
				inst.mu.Lock()
				inst.pauseErr = execenv.ErrUnavailable
				inst.mu.Unlock()
			}
			var faults faulttest.Schedule
			faults.Fail("persist", 2, execenv.ErrUnavailable)
			e.control.SetPersistence(func(r execenv.ControlReceipt) error {
				err := faults.Hit("persist")
				if err != nil && phase == "before rename" {
					return err
				}
				return errors.Join(e.persistReceipt(r), err)
			})
			f.FenceRevision++
			req := execenv.ControlRequest{Fence: f, State: execenv.ControlRunning}
			if r, err := v.Control(t.Context(), req); err == nil || r.Confirmed {
				t.Fatalf("thaw unexpectedly confirmed: %+v %v", r, err)
			}
			if _, err := v.ListProcesses(t.Context()); err == nil {
				t.Fatal("read gate opened")
			}
			inst.mu.Lock()
			contained := inst.paused || inst.stopped
			inst.mu.Unlock()
			if !contained {
				t.Fatal("unconfirmed guest left running")
			}
			if phase == "pause failed" {
				waitLost(t, v)
				return
			}
			states, _, err := loadStates(h.cfg.WorkDir)
			if err != nil || states[v.ID()].Receipt.Confirmed || !states[v.ID()].Paused {
				t.Fatalf("intent not retained: %v", err)
			}
			if r, err := v.Control(t.Context(), req); err != nil || !r.Confirmed {
				t.Fatalf("retry failed: %+v %v", r, err)
			}
		})
	}
}

func TestWallExpiryRetriesExactEpoch(t *testing.T) {
	l := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, l)
	spec := execenv.Spec{ID: "kept", Image: "default"}
	v, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	f := runningFence(t, v)
	e := v.(*environment)
	var faults faulttest.Schedule
	faults.Fail("intent", 1, execenv.ErrUnavailable)
	faults.Fail("stop", 1, execenv.ErrUnavailable)
	inst := l.instance(v.ID())
	inst.mu.Lock()
	inst.stopGate = func() error { return faults.Hit("stop") }
	inst.mu.Unlock()
	e.control.SetPersistence(func(r execenv.ControlReceipt) error {
		if err := faults.Hit("intent"); err != nil {
			return err
		}
		return e.persistReceipt(r)
	})
	timer := lifetime.New(func(r lifetime.Reason) { h.expire(e, r) })
	timer.Start(time.Millisecond, 0)
	defer timer.Stop()
	select {
	case <-e.gone:
	case <-time.After(5 * time.Second):
		t.Fatal("failed persistence left grant live")
	}
	if _, err := v.Control(t.Context(), execenv.ControlRequest{Fence: f, State: execenv.ControlRunning}); !errors.Is(err, execenv.ErrRevoked) {
		t.Fatalf("expired epoch reopened: %v", err)
	}
	select {
	case <-e.retired:
	case <-time.After(5 * time.Second):
		t.Fatal("failed expiry not retried")
	}
	if faults.Count("intent") < 2 || faults.Count("stop") < 2 {
		t.Fatal("cleanup not retried")
	}
	replacement, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	h.expire(e, lifetime.Wall)
	if _, err := replacement.ControlStatus(t.Context()); err != nil {
		t.Fatalf("old timeout hit replacement: %v", err)
	}
}

func TestFailedManualRevokeLeavesDeadlineArmed(t *testing.T) {
	l := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, l)
	v, err := h.Ensure(t.Context(), execenv.Spec{ID: "kept", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	e := v.(*environment)
	var faults faulttest.Schedule
	faults.Fail("stop", 1, execenv.ErrUnavailable)
	l.instance(e.id).stopGate = func() error { return faults.Hit("stop") }
	e.timer = lifetime.New(func(r lifetime.Reason) { h.expire(e, r) })
	e.timer.Start(250*time.Millisecond, 0)
	defer e.timer.Stop()
	if err := v.Revoke(t.Context()); !errors.Is(err, execenv.ErrUnavailable) {
		t.Fatalf("manual revoke: %v", err)
	}
	select {
	case <-e.retired:
	case <-time.After(5 * time.Second):
		t.Fatal("failed manual revoke cancelled the deadline")
	}
	r, err := h.Ready(t.Context())
	if err != nil || r.Operations.CleanupRetries != 1 || r.Operations.CleanupFailures != 1 {
		t.Errorf("missing retry metrics: %+v %v", r.Operations, err)
	}
}
