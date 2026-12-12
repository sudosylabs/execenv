package isolated

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/execenvtest"
	"github.com/sudosylabs/execenv/internal/procs"
)

// An idle grant set to suspend is saved and releases its CPU and memory;
// the caller's thaw restores it with its processes and their state.
func TestIdleSuspendReleasesAndResumes(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "dozing", Image: "default", IdleTimeout: 150 * time.Millisecond, IdleAction: execenv.IdleSuspend}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	sh := execenvtest.StartShell(t, env, fence, "sh")
	if err := sh.Type(`kept=asleep; echo set""-done`); err != nil {
		t.Fatal(err)
	}
	sh.Expect("set-done")
	_ = sh.Attachment().Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		report, err := h.Ready(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		receipt, _ := env.ControlStatus(t.Context())
		if receipt.State == execenv.ControlFrozen && report.MemoryBytes.Reserved == 0 && report.DiskBytes.Reserved > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not suspended: %+v %+v", receipt, report.MemoryBytes)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(statePath(h.cfg.WorkDir, "dozing")); err != nil {
		t.Fatal(err)
	}
	// An idle suspend keeps the caller's revision; it thaws with its next.
	thawed := fence
	thawed.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: thawed, State: execenv.ControlRunning}); err != nil {
		t.Fatalf("thaw of a suspended grant: %v", err)
	}
	report, _ := h.Ready(t.Context())
	if report.MemoryBytes.Reserved == 0 || launch.restores != 1 || launch.starts != 1 {
		t.Fatalf("resume: reserved %+v, restores %d, starts %d", report.MemoryBytes, launch.restores, launch.starts)
	}
	info, err := env.Process(t.Context(), "sh")
	if err != nil || !info.Running {
		t.Fatalf("Process() after resume = %+v, %v", info, err)
	}
	typeAndExpect(t, env, thawed, "sh", info, "echo $kept-y", "asleep-y")
}

// A grant suspended when its host went away is adopted suspended, and
// resumes on thaw.
func TestRestartKeepsASuspendedGrant(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "paused", Image: "default", IdleTimeout: 150 * time.Millisecond, IdleAction: execenv.IdleSuspend}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	execenvtest.StartShell(t, env, fence, "sh").Attachment().Close()
	deadline := time.Now().Add(5 * time.Second)
	// A restart reads the state file, so wait for that to say suspended,
	// and for the old host to have stopped the machine: a crash would end
	// the suspend there, but this host carries on.
	for {
		states, _, _ := loadStates(h.cfg.WorkDir)
		report, _ := h.Ready(t.Context())
		if states["paused"].Suspended && report.MemoryBytes.Reserved == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not suspended")
		}
		time.Sleep(20 * time.Millisecond)
	}
	h2 := restart(t, h)
	report, _ := h2.Ready(t.Context())
	if report.MemoryBytes.Reserved != 0 || report.Grants != 1 {
		t.Fatalf("adopted suspended grant reserves %+v (grants %d)", report.MemoryBytes, report.Grants)
	}
	again, err := h2.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	execenvtest.CheckClosedGate(t, again, fence, execenv.ErrFrozen)
	thawed := fence
	thawed.FenceRevision++
	if _, err := again.Control(t.Context(), execenv.ControlRequest{Fence: thawed, State: execenv.ControlRunning}); err != nil {
		t.Fatalf("thaw after restart: %v", err)
	}
	if info, err := again.Process(context.Background(), "sh"); err != nil || !info.Running {
		t.Fatalf("Process() = %+v, %v", info, err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		report, _ := h2.Ready(t.Context())
		if report.MemoryBytes.Reserved == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("adopted grant did not suspend after its second idle period")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A grant starts from the template of its image with exactly its memory,
// a network device when it has one, and the fewest virtual CPUs that
// cover it; another memory size, or a network template not yet ready,
// boots.
func TestTemplatePick(t *testing.T) {
	small := Shape{Name: "small", VCPUs: 1, MemoryBytes: 512 << 20}
	wide := Shape{Name: "wide", VCPUs: 4, MemoryBytes: 512 << 20}
	big := Shape{Name: "big", VCPUs: 2, MemoryBytes: 1 << 30}
	tpl := &templates{records: map[templateKey]*templateRecord{
		{"default", "small", false}: {image: "default", shape: small, ready: true},
		{"default", "small", true}:  {image: "default", shape: small, net: true, ready: true},
		{"default", "wide", false}:  {image: "default", shape: wide, ready: true},
		{"default", "wide", true}:   {image: "default", shape: wide, net: true, ready: false},
		{"default", "big", false}:   {image: "default", shape: big, ready: false},
	}}
	spec := func(cpu, mem int64, network execenv.Network) execenv.Spec {
		return execenv.Spec{ID: "g", Image: "default", Network: network, Resources: execenv.Resources{CPUMillis: cpu, MemoryBytes: mem}}
	}
	if r, ok := tpl.pick(spec(500, 512<<20, execenv.NetworkNone)); !ok || r.shape.Name != "small" {
		t.Fatalf("half a CPU picked %+v %v", r.shape, ok)
	}
	if r, ok := tpl.pick(spec(2500, 512<<20, execenv.NetworkNone)); !ok || r.shape.Name != "wide" || r.net {
		t.Fatalf("2.5 CPUs picked %+v %v", r.shape, ok)
	}
	if r, ok := tpl.pick(spec(500, 512<<20, execenv.NetworkAllowlist)); !ok || r.shape.Name != "small" || !r.net {
		t.Fatalf("a network grant picked %+v net %v, %v", r.shape, r.net, ok)
	}
	for _, s := range []execenv.Spec{
		spec(500, 768<<20, execenv.NetworkNone),
		spec(2500, 512<<20, execenv.NetworkAllowlist),
		spec(5000, 512<<20, execenv.NetworkNone),
		spec(1000, 1<<30, execenv.NetworkNone),
	} {
		if r, ok := tpl.pick(s); ok {
			t.Fatalf("%+v picked %+v", s.Resources, r.shape)
		}
	}
}

// A grant its caller froze is saved once idle like a running one, keeping
// the caller's frozen receipt; the caller's thaw restores the machine.
func TestIdleSuspendOfAFrozenGrant(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "parked", Image: "default", IdleTimeout: 150 * time.Millisecond, IdleAction: execenv.IdleSuspend}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	sh := execenvtest.StartShell(t, env, fence, "sh")
	if err := sh.Type(`kept=frozen; echo set""-done`); err != nil {
		t.Fatal(err)
	}
	sh.Expect("set-done")
	_ = sh.Attachment().Close()
	frozen := fence
	frozen.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: frozen, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		states, _, _ := loadStates(h.cfg.WorkDir)
		report, _ := h.Ready(t.Context())
		if states["parked"].Suspended && states["parked"].Receipt.Fence == frozen && report.MemoryBytes.Reserved == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("frozen grant not suspended: %+v %+v", states["parked"], report.MemoryBytes)
		}
		time.Sleep(20 * time.Millisecond)
	}
	thawed := frozen
	thawed.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: thawed, State: execenv.ControlRunning}); err != nil {
		t.Fatalf("thaw of a suspended frozen grant: %v", err)
	}
	if launch.restores != 1 || launch.starts != 1 {
		t.Fatalf("resume: restores %d, starts %d", launch.restores, launch.starts)
	}
	info, err := env.Process(t.Context(), "sh")
	if err != nil || !info.Running {
		t.Fatalf("Process() after resume = %+v, %v", info, err)
	}
	typeAndExpect(t, env, thawed, "sh", info, "echo $kept-y", "frozen-y")
}

func TestProcessDeadlinesAcrossIsolatedSuspend(t *testing.T) {
	host := testHost(t, func() error { return nil }, &recordingLauncher{})
	env, err := host.Ensure(t.Context(), execenv.Spec{ID: "suspended-deadline", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	grant := env.(*environment)
	// The manager before suspend sees an earlier time. Resume creates a
	// new manager with wall time, simulating an hour spent on disk.
	grant.mu.Lock()
	grant.procs = procs.NewWithClock(grant.startProcess, func() time.Time { return time.Now().Add(-time.Hour) })
	grant.mu.Unlock()
	fence := runningFence(t, env)
	for _, process := range []execenv.ProcessSpec{
		{Tag: "hard-timeout", Argv: []string{"sleep", "30"}, Timeout: 30 * time.Minute},
		{Tag: "attached-grace", Argv: []string{"sleep", "30"}, DetachGrace: time.Minute},
	} {
		if _, err := env.Start(t.Context(), fence, process); err != nil {
			t.Fatal(err)
		}
	}
	before, err := env.AttachProcess(t.Context(), "attached-grace", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	saved, err := grant.control.Suspend(t.Context(), func(done execenv.ControlReceipt) error {
		return grant.suspend(t.Context(), done)
	})
	if err != nil || !saved {
		t.Fatalf("suspend = %v, %v", saved, err)
	}
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
		t.Fatal(err)
	}
	a, err := env.AttachProcess(t.Context(), "hard-timeout", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		out, err := a.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for overdue timeout: %v", err)
		}
		if out.Kind == execenv.OutputExit {
			if out.Exit.Signal != int(syscall.SIGTERM) {
				t.Fatalf("exit after resume = %+v, want SIGTERM", out.Exit)
			}
			break
		}
	}
	if info, err := env.Process(ctx, "attached-grace"); err != nil || !info.Running {
		t.Fatalf("detach grace elapsed during suspend: %+v, %v", info, err)
	}
}

func TestTimedOutProcessReadKeepsGrantActive(t *testing.T) {
	host := testHost(t, func() error { return nil }, &recordingLauncher{})
	execenvtest.CheckAttachmentIdleHold(t, host)
}
