package isolated

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/sudosylabs/execenv"
)

func snapshotFixture(t *testing.T, root, rel string, n int64) string {
	t.Helper()
	name := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(name, n); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestSnapshotInventoryIncludesRetainedLinksAndStaging(t *testing.T) {
	dir := t.TempDir()
	body := snapshotFixture(t, dir, "grants/a/suspended/memory", 1<<20)
	snapshotFixture(t, dir, "grants/a/suspended/vmstate", 4096)
	snapshotFixture(t, dir, "grants/a/workspace/unrelated", 8<<20)
	snapshotFixture(t, dir, "templates/shape/memory", 2<<20)
	snapshotFixture(t, dir, "templates/shape/template.json", 4096)
	snapshotFixture(t, dir, "templates/shape.build/saved/memory", 3<<20)
	snapshotFixture(t, dir, "jails/runtime/a/root/.snapshot-left/memory", 4<<20)
	link := filepath.Join(dir, "jails/runtime/a/root/memory")
	if err := os.Link(body, link); err != nil {
		t.Fatal(err)
	}
	const want = grantMetadata + (10 << 20) + 2*4096
	const next = 128 << 20
	open := func() *snapshotBudget {
		t.Helper()
		b, err := openSnapshotBudget(dir, want+next+snapshotOverhead+recoveryHeadroom-1)
		if err != nil {
			t.Fatal(err)
		}
		b.available = func(string) (int64, error) { return math.MaxInt64, nil }
		if b.used != want {
			t.Fatalf("charged %d, want %d", b.used, want)
		}
		return b
	}
	b := open()
	if _, err := b.stage(next, false); !errors.Is(err, execenv.ErrCapacity) {
		t.Fatalf("overlap allowed: %v", err)
	}
	if err := os.Remove(body); err != nil {
		t.Fatal(err)
	}
	// Simulate restart after the old load pair survives only as jail links.
	b = open()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	release, err := b.stage(next, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := b.stage(next, false); !errors.Is(err, execenv.ErrCapacity) {
		t.Fatalf("concurrent saves overcommitted: %v", err)
	}
	// Failure leaves a partial output. Releasing the active reservation
	// must not allow the same storage to be promised twice.
	snapshotFixture(t, dir, "jails/runtime/a/root/.snapshot-new/memory", 1<<20)
	release()
	if _, err := b.stage(next, false); !errors.Is(err, execenv.ErrCapacity) {
		t.Fatalf("forgot failed cleanup: %v", err)
	}
}

func TestSnapshotBudgetPreservesRecoveryHeadroom(t *testing.T) {
	const memory = 128 << 20
	const template = memory + snapshotOverhead + templateDiskBytes
	dir := t.TempDir()
	b, err := openSnapshotBudget(dir, template+recoveryHeadroom)
	if err != nil {
		t.Fatal(err)
	}
	b.available = func(string) (int64, error) { return template + recoveryHeadroom - 1, nil }
	if _, err := b.stage(memory, true); !errors.Is(err, execenv.ErrCapacity) {
		t.Fatalf("physical capacity: %v", err)
	}
	b.available = func(string) (int64, error) { return template + recoveryHeadroom, nil }
	release, err := b.stage(memory, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.createGrant(filepath.Join(dir, "grants", "next"), "next"); !errors.Is(err, execenv.ErrCapacity) {
		t.Fatalf("metadata overcommit: %v", err)
	}
	release()
	if _, err := b.stage(math.MaxInt64, true); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("overflow: %v", err)
	}
	if _, err := openSnapshotBudget(dir, -1); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("negative budget: %v", err)
	}
}

func TestSuspensionStorageRefusalKeepsFrozenMachineAndLink(t *testing.T) {
	h := testHost(t, func() error { return nil }, &recordingLauncher{})
	env, err := h.Ensure(t.Context(), execenv.Spec{ID: "sleep", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	e := env.(*environment)
	fence := runningFence(t, env)
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	h.snapshots.limit = grantMetadata + recoveryHeadroom
	if ran, err := e.control.Suspend(t.Context(), func(done execenv.ControlReceipt) error { return e.suspend(t.Context(), done) }); !ran || !errors.Is(err, execenv.ErrCapacity) {
		t.Fatalf("suspend: %v %v", ran, err)
	}
	if _, err := os.Stat(e.suspendDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected save: %v", err)
	}
	fence.FenceRevision++
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
		t.Fatalf("thaw after quota refusal: %v", err)
	}
}

func TestTemplateBuildHoldsStagingUntilCleanupSucceeds(t *testing.T) {
	h := testHost(t, func() error { return nil }, &recordingLauncher{})
	builder := &retryingTemplateBuilder{}
	rec := &templateRecord{image: "default", shape: Shape{Name: "small", VCPUs: 1, MemoryBytes: 512 << 20}}
	rec.dir = rec.key().directory(h.cfg.WorkDir, "")
	h.templates.records[rec.key()] = rec
	h.snapshots.limit = recoveryHeadroom + rec.shape.MemoryBytes + snapshotOverhead + templateDiskBytes
	h.snapshots.available = func(string) (int64, error) { return math.MaxInt64, nil }
	h.buildOne(t.Context(), builder, *rec)
	if _, err := h.snapshots.stage(rec.shape.MemoryBytes, false); !errors.Is(err, execenv.ErrCapacity) {
		t.Fatalf("unfinished cleanup released headroom: %v", err)
	}
	h.buildOne(t.Context(), builder, *rec)
	if builder.calls != 2 || !builder.stopped || h.snapshots.pending != 0 {
		t.Fatal("template cleanup did not release its reservation")
	}
}
