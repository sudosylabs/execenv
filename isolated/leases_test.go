package isolated

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/sudosylabs/execenv"
)

func TestSubnetLeaseSurvivesSuspensionAndRestart(t *testing.T) {
	h := testHost(t, func() error { return nil }, &recordingLauncher{})
	h.cfg.Allow = []string{"192.0.2.1"}
	const first, second execenv.ID = "first", "second"
	spec := func(id execenv.ID) execenv.Spec {
		return execenv.Spec{ID: id, Image: "default", Network: execenv.NetworkAllowlist}
	}
	if _, err := h.Ensure(t.Context(), spec(first)); err != nil {
		t.Fatal(err)
	}
	env, err := h.Ensure(t.Context(), spec(second))
	if err != nil {
		t.Fatal(err)
	}
	firstLease, secondLease := h.links.lease(first), h.links.lease(second)
	link := *h.attach.(*recordingAttacher).last
	if firstLease == 0 || secondLease == 0 || firstLease == secondLease {
		t.Fatal("distinct grants share a lease")
	}
	fence := runningFence(t, env)
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	e := env.(*environment)
	if ran, err := e.control.Suspend(t.Context(), func(done execenv.ControlReceipt) error { return e.suspend(t.Context(), done) }); !ran || err != nil {
		t.Fatalf("suspend: %v, %v", ran, err)
	}
	if h.links.lease(second) != secondLease {
		t.Fatal("suspend released guest address")
	}
	next := restart(t, h)
	defer next.Revoke(t.Context(), first)
	defer next.Revoke(t.Context(), second)
	if next.links.lease(first) != firstLease || next.links.lease(second) != secondLease {
		t.Fatal("lease changed across restart")
	}
	again, err := next.Ensure(t.Context(), spec(second))
	if err != nil {
		t.Fatal(err)
	}
	fence.FenceRevision++
	if _, err := again.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
		t.Fatal(err)
	}
	if got := next.attach.(*recordingAttacher).last; got.GuestIP != link.GuestIP || got.HostIP != link.HostIP || got.MAC != link.MAC || got.HostMAC != link.HostMAC || got.Dev != link.Dev {
		t.Fatalf("restored link changed: %+v, was %+v", got, link)
	}
	if err := next.Revoke(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if next.links.lease(first) != 0 {
		t.Fatal("revocation retained lease")
	}
	if _, err := next.Ensure(t.Context(), spec(first)); err != nil {
		t.Fatal(err)
	}
	if next.links.lease(first) != firstLease {
		t.Fatal("released lease did not return to pool")
	}
}

func TestConcurrentSubnetAdmissionAndReuse(t *testing.T) {
	h := Host{attach: &recordingAttacher{}}
	var group sync.WaitGroup
	for i := range subnetCount {
		group.Go(func() {
			id := execenv.ID(fmt.Sprintf("grant-%d", i))
			if _, err := h.setupNetwork(id, []string{"192.0.2.1"}); err != nil {
				t.Errorf("setup: %v", err)
			}
		})
	}
	group.Wait()
	if len(h.links.held) != subnetCount {
		t.Fatal("concurrent allocation lost leases")
	}
	if _, err := h.setupNetwork("overflow", nil); !errors.Is(err, execenv.ErrNetwork) {
		t.Fatalf("exhausted pool: %v", err)
	}
	available := h.links.lease("grant-0")
	h.links.release("grant-0")
	if _, err := h.setupNetwork("overflow", []string{"192.0.2.1"}); err != nil || h.links.lease("overflow") != available {
		t.Fatalf("reuse: %v", err)
	}
}

type occupiedAttacher struct{ busy string }

func (a *occupiedAttacher) Setup(plan netAttach, _ []string) (*netAttach, error) {
	if plan.HostIP == a.busy {
		return nil, subnetTaken
	}
	return &plan, nil
}

func TestFreshAdmissionSkipsBusySubnetButRestoreKeepsLease(t *testing.T) {
	const id execenv.ID = "grant"
	a := &occupiedAttacher{busy: planAttach(id, nil).HostIP}
	h := Host{attach: a}
	att, err := h.setupNetwork(id, nil)
	if err != nil || att.HostIP == a.busy {
		t.Fatalf("fresh allocation: %v", err)
	}
	retained := h.links.lease(id)
	a.busy = att.HostIP
	if _, err := h.setupNetwork(id, nil); !errors.Is(err, execenv.ErrNetwork) || h.links.lease(id) != retained {
		t.Fatalf("restore ignored occupied lease: %v", err)
	}
}

func TestRecoveryRequiresDistinctSavedSubnets(t *testing.T) {
	const first, second execenv.ID = "first", "second"
	saved := grantState{Spec: execenv.Spec{ID: first, Network: execenv.NetworkAllowlist}, Suspended: true}
	var links subnetPool
	if err := links.recover(map[execenv.ID]grantState{first: saved}); !errors.Is(err, execenv.ErrNetwork) {
		t.Fatalf("missing lease: %v", err)
	}
	saved.Subnet = firstSubnet
	other := saved
	other.Spec.ID = second
	if err := links.recover(map[execenv.ID]grantState{first: saved, second: other}); !errors.Is(err, execenv.ErrNetwork) {
		t.Fatalf("duplicate lease: %v", err)
	}
}
