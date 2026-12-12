package isolated

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/execenvtest"
	"github.com/sudosylabs/execenv/internal/capacity"
	"github.com/sudosylabs/execenv/internal/grants"
)

// crash ends h as a killed daemon would: its links to the guests drop and
// its lock goes, but nothing is revoked and no machine is stopped.
func (h *Host) crash() {
	h.mu.Lock()
	envs := make([]*environment, 0, len(h.grants))
	for _, env := range h.grants {
		envs = append(envs, env)
	}
	h.grants = map[execenv.ID]*environment{}
	h.mu.Unlock()
	for _, env := range envs {
		env.goneOnce.Do(func() { close(env.gone) })
		env.timer.Stop()
		env.mu.Lock()
		client := env.client
		env.mu.Unlock()
		if client != nil {
			_ = client.Close()
		}
	}
	_ = h.lock.Close()
}

// restart serves h's work directory again with the same launcher.
func restart(t *testing.T, h *Host) *Host {
	t.Helper()
	h.crash()
	pool, err := capacity.New(h.cfg.Capacity, h.cfg.Defaults, h.cfg.GrantMax)
	if err != nil {
		t.Fatal(err)
	}
	next, err := newHost(h.cfg, pool, h.images, h.probe, h.launch, h.attach)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range []execenv.ID{"kept", "paused", "gone"} {
			_ = next.Revoke(context.Background(), id)
		}
		_ = next.lock.Close()
	})
	return next
}

// A restarted host adopts a running grant: same epoch and fence, the shell
// still running with its state, its output at the same offsets.
func TestRestartAdoptsARunningGrant(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "kept", Image: "default"}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	sh := execenvtest.StartShell(t, env, fence, "sh")
	if err := sh.Type("kept=across; echo one\"\"1"); err != nil {
		t.Fatal(err)
	}
	sh.Expect("one1")
	mark := sh.Offset()
	before, err := env.Process(t.Context(), "sh")
	if err != nil {
		t.Fatal(err)
	}

	h2 := restart(t, h)
	again, err := h2.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if again.Epoch() != env.Epoch() {
		t.Fatalf("epoch %q after restart, want %q", again.Epoch(), env.Epoch())
	}
	receipt, err := again.ControlStatus(t.Context())
	if err != nil || receipt.Fence != fence || receipt.State != execenv.ControlRunning {
		t.Fatalf("ControlStatus() = %+v, %v", receipt, err)
	}
	info, err := again.Process(t.Context(), "sh")
	if err != nil || !info.Running || info.PID != before.PID || info.Input != before.Input {
		t.Fatalf("Process() = %+v, %v; before %+v", info, err, before)
	}
	a, err := again.AttachProcess(t.Context(), "sh", map[execenv.Stream]uint64{execenv.StreamPTY: mark})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := again.WriteInput(t.Context(), fence, "sh", info.Input, []byte("echo $kept-x\n")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var seen strings.Builder
	for !strings.Contains(seen.String(), "across-x") {
		ev, err := a.Next(ctx)
		if err != nil {
			t.Fatalf("Next() = %v (saw %q)", err, seen.String())
		}
		if ev.Kind == execenv.OutputData {
			if ev.Offset != mark+uint64(seen.Len()) {
				t.Fatalf("resumed at %d, want %d", ev.Offset, mark+uint64(seen.Len()))
			}
			seen.Write(ev.Data)
		}
	}
	if launch.starts != 1 {
		t.Fatalf("restart booted %d machines, want the one", launch.starts)
	}
}

func TestRestartRetiresUnrecognizedFreeze(t *testing.T) {
	h := testHost(t, func() error { return nil }, &recordingLauncher{})
	spec := execenv.Spec{ID: "paused", Image: "default"}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	states, _, err := loadStates(h.cfg.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	s := states[spec.ID]
	s.Paused = false
	if err := saveState(h.cfg.WorkDir, s); err != nil {
		t.Fatal(err)
	}
	next := restart(t, h)
	if _, err := next.Ensure(t.Context(), spec); !errors.Is(err, execenv.ErrLost) {
		t.Fatalf("unrecognized freeze: %v", err)
	}
}

// A grant frozen when its host went away stays frozen, and thaws under its
// next fence with its processes.
func TestRestartAdoptsAFrozenGrant(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "paused", Image: "default"}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	sh := execenvtest.StartShell(t, env, fence, "sh")
	// Wait for the shell to have run it: one that has not started reading
	// yet may discard what was typed ahead.
	if err := sh.Type(`kept=frozen; echo set""-done`); err != nil {
		t.Fatal(err)
	}
	sh.Expect("set-done")
	frozen := fence
	frozen.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: frozen, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}

	h2 := restart(t, h)
	again, err := h2.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if receipt, err := again.ControlStatus(t.Context()); err != nil || receipt.State != execenv.ControlFrozen || receipt.Fence != frozen {
		t.Fatalf("ControlStatus() = %+v, %v", receipt, err)
	}
	execenvtest.CheckClosedGate(t, again, frozen, execenv.ErrFrozen)
	if _, err := again.WriteInput(t.Context(), frozen, "sh", 0, []byte("x")); !errors.Is(err, execenv.ErrFrozen) {
		t.Fatalf("WriteInput() while frozen = %v, want ErrFrozen", err)
	}
	thawed := frozen
	thawed.FenceRevision++
	if _, err := again.Control(t.Context(), execenv.ControlRequest{Fence: thawed, State: execenv.ControlRunning}); err != nil {
		t.Fatal(err)
	}
	info, err := again.Process(t.Context(), "sh")
	if err != nil || !info.Running {
		t.Fatalf("Process() after thaw = %+v, %v", info, err)
	}
	typeAndExpect(t, again, thawed, "sh", info, "echo $kept-y", "frozen-y")
}

// typeAndExpect types line into a running process at its input offset and
// reads its output, from where it stood, until marker appears.
func typeAndExpect(t *testing.T, env execenv.Env, fence execenv.ProjectionFence, tag string, info execenv.ProcessInfo, line, marker string) {
	t.Helper()
	a, err := env.AttachProcess(t.Context(), tag, info.Output)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := env.WriteInput(t.Context(), fence, tag, info.Input, []byte(line+"\n")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var seen strings.Builder
	for !strings.Contains(seen.String(), marker) {
		ev, err := a.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for %q: %v (saw %q)", marker, err, seen.String())
		}
		seen.Write(ev.Data)
	}
}

// A grant whose machine died while no host ran is lost after the restart,
// and stays lost until revoked.
func TestRestartFindsADeadMachineLost(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "gone", Image: "default"}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	h.crash()
	launch.instance("gone").die()
	pool, _ := capacity.New(h.cfg.Capacity, h.cfg.Defaults, h.cfg.GrantMax)
	h2, err := newHost(h.cfg, pool, h.images, h.probe, h.launch, h.attach)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h2.lock.Close() })
	if _, err := h2.Ensure(t.Context(), spec); !errors.Is(err, execenv.ErrLost) {
		t.Fatalf("Ensure() of a grant lost while down = %v, want ErrLost", err)
	}
	if err := h2.Revoke(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	fresh, err := h2.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Epoch() == env.Epoch() {
		t.Fatal("a revoked loss came back with its old epoch")
	}
	_ = h2.Revoke(context.Background(), "gone")
}

func TestRestartKeepsTheOriginalBootArtifacts(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "kept", Image: "default"}
	if _, err := h.Ensure(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	original := h.grants[spec.ID].image
	next := writeCatalogImage(t, t.TempDir(), "default", "updated")
	h.images[spec.Image] = &imageRecord{image: next}
	recovered := restart(t, h)
	if got := recovered.grants[spec.ID].image; got != original {
		t.Fatalf("recovery attached different boot artifacts to the live grant: %v", got.ID)
	}
}

func TestRecoveryKeepsAmbiguousGrantState(t *testing.T) {
	launch := &sweepingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "kept", Image: "default"}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	h.crash()
	path := statePath(h.cfg.WorkDir, spec.ID)
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(filepath.Dir(path), "sentinel-disk")
	if err := os.WriteFile(disk, []byte("durable synthetic disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(h.cfg.WorkDir, "grants", "unfinished")
	if err := createGrantDir(orphan, "unfinished"); err != nil {
		t.Fatal(err)
	}
	pool := func() *capacity.Pool {
		p, err := capacity.New(h.cfg.Capacity, h.cfg.Defaults, h.cfg.GrantMax)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	start := func() (*Host, error) {
		return newHost(h.cfg, pool(), h.images, h.probe, launch, h.attach)
	}
	baselineSweeps := launch.sweeps
	if _, _, err := readStates(h.cfg.WorkDir, func(path string) ([]byte, error) { return nil, os.ErrPermission }); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("read error = %v", err)
	}
	for name, damaged := range map[string][]byte{
		"invalid JSON": []byte("{"),
		"foreign ID":   bytes.ReplaceAll(valid, []byte(`"kept"`), []byte(`"elsewhere"`)),
		"missing":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			if damaged == nil {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, damaged, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if next, err := start(); err == nil || next != nil {
				t.Fatal("an ambiguous reservation became available")
			}
			if launch.sweeps != baselineSweeps {
				t.Fatal("recovery swept a machine before validating the inventory")
			}
			select {
			case <-launch.instance(spec.ID).Done():
				t.Fatal("monitor ended during rejected recovery")
			default:
			}
			if got, err := os.ReadFile(disk); err != nil || string(got) != "durable synthetic disk" {
				t.Fatal("ambiguous disk changed")
			}
			if _, err := os.Stat(orphan); err != nil {
				t.Fatal("removed an unrelated unfinished creation before inventory validation")
			}
			if err := os.WriteFile(path, valid, 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
	next, err := start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = next.Revoke(context.Background(), spec.ID); _ = next.lock.Close() })
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unfinished directory was not reclaimed: %v", err)
	}
	if got, err := next.LookupEpoch(spec.ID, env.Epoch()); err != nil || got.Epoch() != env.Epoch() {
		t.Fatalf("valid state did not recover: %v", err)
	}
}

type sweepingLauncher struct {
	recordingLauncher
	sweeps int
}

func (l *sweepingLauncher) cleanStale([]machine) error {
	l.sweeps++
	return nil
}

func TestFrozenRetirementDoesNotBlockOtherGrants(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "frozen", Image: "default"}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	fence := runningFence(t, env)
	sh := execenvtest.StartShell(t, env, fence, "frozen-shell")
	fence.FenceRevision++
	if _, err := env.Control(ctx, execenv.ControlRequest{Fence: fence, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	resume := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	inst := launch.instance(spec.ID)
	fail := errors.New("stop fixture failed")
	startOnce := sync.OnceFunc(func() { close(started) })
	attempts := 0
	inst.stopGate = func() error {
		attempts++
		if attempts > 1 {
			return nil
		}
		startOnce()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-resume:
			return fail
		}
	}
	result := make(chan error, 1)
	go func() { result <- env.Revoke(ctx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("frozen teardown could not reach monitor stop")
	}
	work := make(chan error, 1)
	go func() {
		if _, err := h.Ready(ctx); err != nil {
			work <- err
			return
		}
		_, err := h.Ensure(ctx, execenv.Spec{ID: "other", Image: "default"})
		work <- err
	}()
	select {
	case err := <-work:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("unrelated grants were blocked by monitor stop")
	}
	if _, err := h.Ensure(ctx, spec); err == nil {
		t.Fatal("same ID was admitted before destruction")
	}
	for {
		_, err := sh.Attachment().Next(ctx)
		if err != nil {
			if !errors.Is(err, execenv.ErrRevoked) {
				t.Fatalf("attachment terminal cause = %v", err)
			}
			break
		}
	}
	unblock()
	if err := <-result; !errors.Is(err, fail) {
		t.Fatalf("first revoke = %v", err)
	}
	if err := env.Revoke(ctx); err != nil {
		t.Fatal(err)
	}
	if report, err := h.Ready(ctx); err != nil || report.Grants != 1 || report.MemoryBytes.Reserved != execenv.DefaultGrant.MemoryBytes {
		t.Fatalf("resources after retry = %+v, %v", report, err)
	}
	next, err := h.Ensure(ctx, spec)
	if err != nil || next.Epoch() == env.Epoch() {
		t.Fatalf("same ID did not become available after stop: %v", err)
	}
}

func TestRecoveryCanFinishAfterSilentGuestCancels(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	spec := execenv.Spec{ID: "kept", Image: "default"}
	if _, err := h.Ensure(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	h.crash()
	inst := launch.instance(spec.ID)
	accepted := make(chan struct{})
	peerClosed := make(chan struct{})
	pool, err := capacity.New(h.cfg.Capacity, h.cfg.Defaults, h.cfg.GrantMax)
	if err != nil {
		t.Fatal(err)
	}
	next := &Host{cfg: h.cfg, pool: pool, launch: silentAdoptLauncher{
		launcher: launch, adopted: silentRecoveryInstance{instance: inst, accepted: accepted, peerClosed: peerClosed},
	}, grants: map[execenv.ID]*environment{}, lost: map[execenv.ID]*environment{}}
	next.hub = grants.New(next.grantSnapshot)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		next.mu.Lock()
		err := next.recover(ctx)
		next.mu.Unlock()
		finished <- err
	}()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("recovery did not reach guest handshake")
	}
	cancel()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("silent link prevented recovery from completing")
	}
	select {
	case <-peerClosed:
	case <-time.After(time.Second):
		t.Fatal("guest peer was left open")
	}
	if len(next.grants) != 0 || next.lost[spec.ID] == nil {
		t.Fatal("recovery did not record the ended occupancy")
	}
}

type silentAdoptLauncher struct {
	launcher
	adopted instance
}

func (l silentAdoptLauncher) Adopt(context.Context, machine) (instance, error) {
	return l.adopted, nil
}

type silentRecoveryInstance struct {
	instance
	accepted, peerClosed chan struct{}
}

func (s silentRecoveryInstance) Connect(ctx context.Context) (net.Conn, error) {
	a, b := net.Pipe()
	go func() {
		defer b.Close()
		defer close(s.peerClosed)
		close(s.accepted)
		_, _ = io.Copy(io.Discard, b)
	}()
	err := guestHandshake(ctx, a, func() error { return connectGuest(a, 5000) })
	if err != nil {
		a.Close()
		return nil, err
	}
	return a, nil
}

func TestRestartPreservesLossOfTerminalEpoch(t *testing.T) {
	l := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, l)
	spec := execenv.Spec{ID: "gone", Image: "default"}
	v, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	f := runningFence(t, v)
	l.instance(spec.ID).die()
	waitLost(t, v)
	h = restart(t, h)
	old, err := h.LookupEpoch(spec.ID, v.Epoch())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.ControlStatus(t.Context()); !errors.Is(err, execenv.ErrLost) {
		t.Fatalf("status: %v", err)
	}
	execenvtest.CheckClosedGate(t, old, f, execenv.ErrLost)
	if err := old.MakeDirectory(t.Context(), f, "after", false); !errors.Is(err, execenv.ErrLost) {
		t.Fatalf("write: %v", err)
	}
	if _, err := h.Ensure(t.Context(), spec); !errors.Is(err, execenv.ErrLost) {
		t.Fatalf("ensure: %v", err)
	}
}

func TestRevokeAtEnsurePublication(t *testing.T) {
	h := testHost(t, func() error { return nil }, &recordingLauncher{})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for range 8 {
		done := make(chan error, 1)
		go func() { _, err := h.Ensure(ctx, execenv.Spec{ID: "kept", Image: "default"}); done <- err }()
		for {
			grants, err := h.ListGrants(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(grants) > 0 && grants[0].State == execenv.GrantRunning {
				break
			}
			time.Sleep(10 * time.Microsecond)
		}
		if err := h.Revoke(ctx, "kept"); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
