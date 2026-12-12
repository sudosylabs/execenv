package isolated

import (
	"errors"
	"testing"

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
