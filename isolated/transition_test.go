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

func TestLostStopFailureKeepsDeadlineAndReservation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wall, idle time.Duration
	}{
		{"wall", time.Nanosecond, 0},
		{"idle", 0, time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &recordingLauncher{}
			h := testHost(t, func() error { return nil }, l)
			h.cfg.Allow = []string{"192.0.2.1"}
			spec := execenv.Spec{ID: "kept", Image: "default", Network: execenv.NetworkAllowlist}
			v, err := h.Ensure(t.Context(), spec)
			if err != nil {
				t.Fatal(err)
			}
			e := v.(*environment)
			var faults faulttest.Schedule
			faults.Fail("stop", 1, execenv.ErrUnavailable)
			finished := make(chan struct{}, 1)
			e.timer = lifetime.New(func(r lifetime.Reason) {
				h.expire(e, r)
				select {
				case finished <- struct{}{}:
				default:
				}
			})
			retried, release := make(chan struct{}), make(chan struct{})
			var before execenv.Report
			h.pool.Fill(&before)
			inst := l.instance(e.id)
			inst.mu.Lock()
			inst.stopGate = func() error {
				if err := faults.Hit("stop"); err != nil {
					// Make the deadline due at the injected failure. The cleanup
					// lock keeps retirement behind this attempt.
					e.timer.Start(tc.wall, tc.idle)
					return err
				}
				if faults.Count("stop") == 2 {
					close(retried)
					<-release
				}
				return nil
			}
			inst.mu.Unlock()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			h.lose(e, nil)
			defer e.timer.Stop()
			select {
			case <-retried:
			case <-time.After(3 * time.Second):
				t.Fatal("failed stop cancelled the deadline")
			}
			var during execenv.Report
			h.pool.Fill(&during)
			if h.links.lease(e.id) == 0 || before.MemoryBytes.Reserved == 0 || before.MemoryBytes.Reserved != during.MemoryBytes.Reserved || before.DiskBytes.Reserved != during.DiskBytes.Reserved {
				t.Error("reservation released before stop completed")
			}
			close(release)
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("cleanup retry never completed")
			}
			var after execenv.Report
			h.pool.Fill(&after)
			if h.links.lease(e.id) != 0 || after.MemoryBytes.Reserved != 0 || after.DiskBytes.Reserved != 0 || faults.Count("stop") != 2 {
				t.Error("failed to release after successful stop")
			}

			checkLost := func(host *Host) {
				t.Helper()
				if _, err := host.Ensure(t.Context(), spec); !errors.Is(err, execenv.ErrLost) {
					t.Fatalf("Ensure after cleanup: %v, want ErrLost", err)
				}
				if _, err := host.LookupEpoch(e.id, e.Epoch()); err != nil {
					t.Fatalf("lost epoch missing: %v", err)
				}
				if r, err := host.Ready(t.Context()); err != nil || r.Lost != 1 || r.Grants != 0 {
					t.Fatalf("lost=%d grants=%d: %v", r.Lost, r.Grants, err)
				}
			}
			checkLost(h)
			// A wall callback already queued at cleanup may still run.
			h.expire(e, lifetime.Wall)
			checkLost(h)
			next := restart(t, h)
			checkLost(next)
			if err := next.Revoke(t.Context(), e.id); err != nil {
				t.Fatal(err)
			}
			replacement, err := next.Ensure(t.Context(), spec)
			if err != nil || replacement.Epoch() == e.Epoch() {
				t.Fatalf("expected a fresh epoch after revoke: %v", err)
			}
		})
	}
}
