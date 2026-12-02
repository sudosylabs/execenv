//go:build linux || darwin

package journal

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/tree"
)

type testWriteBarrier struct {
	inside   bool
	poisoned bool
	calls    int
}

func (b *testWriteBarrier) Stopped(ctx context.Context, fn func() error) error {
	b.calls++
	if b.poisoned {
		return execenv.ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.inside = true
	defer func() { b.inside = false }()
	if err := fn(); err != nil {
		b.poisoned = true
		return err
	}
	return nil
}
func journalFixture(t *testing.T) (*Journal, execenv.ProjectionFence, *testWriteBarrier) {
	t.Helper()
	barrier := &testWriteBarrier{}
	j := New(t.TempDir(), testStore(t), barrier, func(string) error {
		if !barrier.inside {
			t.Fatal("disk ownership changed outside barrier")
		}
		return nil
	})
	t.Cleanup(j.Close)
	fence := execenv.ProjectionFence{ExecutionGrantID: "grant", EnvironmentEpoch: "epoch", FenceRevision: 1}
	ref, err := testUpload(t, j, fence, "base")
	if err != nil {
		t.Fatal(err)
	}
	request := execenv.ProjectionInitialization{Fence: fence, MutationID: "init", WorkspaceCursor: 10, Entries: []execenv.ProjectionEntry{{EntryID: "dir", Kind: execenv.ProjectionDirectory, Path: "dir"}, {EntryID: "file", Kind: execenv.ProjectionFile, Path: "dir/file", ContentVersion: "v1", Content: &ref}}}
	if _, err := j.Initialize(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	return j, fence, barrier
}

func TestLaggedJournalRetainsPagesAndCommittedReceipts(t *testing.T) {
	j, fence, _ := journalFixture(t)
	if err := os.WriteFile(filepath.Join(j.home, "guest"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	initial, err := j.Observe(t.Context(), fence, 0, 1)
	if err != nil || len(initial.Observations) != 1 {
		t.Fatalf("initial page: %+v, %v", initial, err)
	}
	ref, err := testUpload(t, j, fence, "next")
	if err != nil {
		t.Fatal(err)
	}
	req := execenv.ProjectionApply{
		Fence: fence, MutationID: "next", FromWorkspaceCursor: 10, ThroughWorkspaceCursor: 11, ExpectedHostCursor: initial.HostCursor,
		Mutations: []execenv.ProjectionMutation{{JournalCursor: 11, EntryID: "file", Kind: execenv.ProjectionFile,
			Operation: execenv.ProjectionWrite, Path: "dir/file", ExpectedContentVersion: "v1", ResultingContentVersion: "v2", Content: &ref}},
	}
	applied, err := j.Apply(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	j.log.Lagged()
	got, err := j.Observe(t.Context(), fence, 0, 1)
	if err != nil || !reflect.DeepEqual(got, initial) {
		t.Fatalf("retained page: %+v, %v", got, err)
	}
	if _, err := j.Observe(t.Context(), fence, 1, 1); !errors.Is(err, execenv.ErrLagged) {
		t.Fatalf("end of retained page: %v", err)
	}
	replayed, err := j.Apply(t.Context(), req)
	if err != nil || !reflect.DeepEqual(replayed, applied) {
		t.Fatalf("receipt replay: %+v, %v", replayed, err)
	}
}
func TestDiskJournalPreservesUnrelatedGuestWriteAndExactReplay(t *testing.T) {
	j, fence, barrier := journalFixture(t)
	if err := os.WriteFile(filepath.Join(j.home, "unrelated"), []byte("guest"), 0600); err != nil {
		t.Fatal(err)
	}
	ref, err := testUpload(t, j, fence, "saved")
	if err != nil {
		t.Fatal(err)
	}
	request := execenv.ProjectionApply{Fence: fence, MutationID: "save", FromWorkspaceCursor: 10, ThroughWorkspaceCursor: 11, Mutations: []execenv.ProjectionMutation{{JournalCursor: 11, EntryID: "file", Kind: execenv.ProjectionFile, Operation: execenv.ProjectionWrite, Path: "dir/file", ExpectedContentVersion: "v1", ResultingContentVersion: "v2", Content: &ref}}}
	if _, err := j.Apply(t.Context(), request); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("unseen host cursor: %v", err)
	}
	if barrier.poisoned {
		t.Fatal("safe cursor refusal destroyed resumable guest")
	}
	page, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil || len(page.Observations) != 1 {
		t.Fatalf("pending guest change: %+v %v", page, err)
	}
	request.ExpectedHostCursor = page.HostCursor
	receipt, err := j.Apply(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(j.home, "dir/file"))
	if err != nil || string(body) != "saved" {
		t.Fatalf("saved bytes: %q %v", body, err)
	}
	if err := os.WriteFile(filepath.Join(j.home, "dir/file"), []byte("later guest"), 0600); err != nil {
		t.Fatal(err)
	}
	replay, err := j.Apply(t.Context(), request)
	if err != nil || !reflect.DeepEqual(receipt, replay) {
		t.Fatalf("exact retry: %+v %v", replay, err)
	}
	events, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil || len(events.Observations) != 2 {
		t.Fatalf("projection echo or lost guest event: %+v %v", events, err)
	}
	if events.Observations[1].ExpectedContentVersion != "v2" || events.Observations[1].BasedOnWorkspaceCursor != 11 {
		t.Fatal("guest event lost original projected baseline")
	}
	reader, err := j.Content(fence, *events.Observations[0].Content)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err = io.ReadAll(reader)
	if err != nil || string(body) != "guest" {
		t.Fatalf("unrelated immutable content lost: %q %v", body, err)
	}
}
func TestDiskJournalCapturesSemanticDirectoryMove(t *testing.T) {
	j, fence, _ := journalFixture(t)
	identity := j.snapshot.Nodes["dir/file"].Identity
	if err := os.Rename(filepath.Join(j.home, "dir"), filepath.Join(j.home, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(j.home, "moved/file"), []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	page, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil || len(page.Observations) != 2 {
		t.Fatalf("directory move: %+v %v", page, err)
	}
	if page.Observations[0].Operation != execenv.ObservationMove || page.Observations[0].Kind != execenv.ProjectionDirectory || page.Observations[1].NodeIdentity != identity || page.Observations[1].ExpectedContentVersion != "v1" {
		t.Fatalf("subtree identity/version lost: %+v", page)
	}
}
func TestDiskJournalRefusesSameFileConflictAndPoisonsUncertainCommit(t *testing.T) {
	j, fence, barrier := journalFixture(t)
	if err := os.WriteFile(filepath.Join(j.home, "dir/file"), []byte("guest"), 0600); err != nil {
		t.Fatal(err)
	}
	page, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := testUpload(t, j, fence, "save")
	if err != nil {
		t.Fatal(err)
	}
	request := execenv.ProjectionApply{Fence: fence, MutationID: "save", FromWorkspaceCursor: 10, ThroughWorkspaceCursor: 11, ExpectedHostCursor: page.HostCursor, Mutations: []execenv.ProjectionMutation{{JournalCursor: 11, EntryID: "file", Kind: execenv.ProjectionFile, Operation: execenv.ProjectionWrite, Path: "dir/file", ExpectedContentVersion: "v1", ResultingContentVersion: "v2", Content: &ref}}}
	if _, err := j.Apply(t.Context(), request); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("guest overwritten: %v", err)
	}
	if barrier.poisoned {
		t.Fatal("precondition refusal poisoned occupancy")
	}
	// A failure after disk mutation must not claim success or allow another
	// ordinary operation to reuse uncertain state.
	request.Mutations[0] = execenv.ProjectionMutation{JournalCursor: 11, EntryID: "other", Kind: execenv.ProjectionFile, Operation: execenv.ProjectionCreate, Path: "other", ResultingContentVersion: "v2", Content: &ref}
	j.own = func(string) error { return errors.New("ownership write failed") }
	if _, err := j.Apply(t.Context(), request); err == nil {
		t.Fatal("uncertain commit acknowledged")
	}
	if !barrier.poisoned {
		t.Fatal("partially mutated disk left usable")
	}
	if j.state.Cursor() != 10 {
		t.Fatal("failed commit advanced acknowledged cursor")
	}
	if _, err := j.Apply(t.Context(), request); !errors.Is(err, execenv.ErrUnavailable) {
		t.Fatalf("poisoned retry: %v", err)
	}
}

func TestNativeConfirmedGuestCreateDoesNotOverwriteLaterWrite(t *testing.T) {
	j, fence, _ := journalFixture(t)
	name := filepath.Join(j.home, "guest")
	if err := os.WriteFile(name, []byte("accepted"), 0600); err != nil {
		t.Fatal(err)
	}
	page, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil {
		t.Fatal(err)
	}
	event := page.Observations[0]
	if err := os.WriteFile(name, []byte("later"), 0600); err != nil {
		t.Fatal(err)
	}
	reference, err := testUpload(t, j, fence, "accepted")
	if err != nil {
		t.Fatal(err)
	}
	mutation := execenv.ProjectionMutation{JournalCursor: 11, EntryID: "guest-entry", Kind: execenv.ProjectionFile, Operation: execenv.ProjectionCreate, Path: "guest", ResultingContentVersion: "v1", Content: &reference}
	binding := execenv.ObservationProjection{Fence: fence, HostSequence: event.HostSequence, Mutation: mutation}
	if err := j.Confirm(binding); err != nil {
		t.Fatal(err)
	}
	if err := j.Acknowledge(fence, event.HostSequence); err != nil {
		t.Fatal(err)
	}
	request := execenv.ProjectionApply{Fence: fence, MutationID: "accepted-guest", FromWorkspaceCursor: 10, ThroughWorkspaceCursor: 11, ExpectedHostCursor: 1, Mutations: []execenv.ProjectionMutation{mutation}}
	if _, err := j.Apply(t.Context(), request); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("later unseen guest cursor: %v", err)
	}
	request.ExpectedHostCursor = 2
	if _, err := j.Apply(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(name)
	if err != nil || string(body) != "later" {
		t.Fatalf("accepted create replay overwrote later write: %q %v", body, err)
	}
	if j.state.Nodes()["guest"].Identity != event.NodeIdentity {
		t.Fatal("guest identity not adopted into projection")
	}
	page, err = j.Observe(t.Context(), fence, 1, 128)
	if err != nil || len(page.Observations) != 1 || page.Observations[0].Operation != execenv.ObservationWriteFile {
		t.Fatalf("later original event lost: %+v %v", page, err)
	}
	if err := j.Confirm(binding); err != nil {
		t.Fatalf("binding retry after acknowledgement: %v", err)
	}
}

// Observe never stops the workload: a guest change is captured with every
// writer still running.
func TestObserveNeverStopsTheWorkload(t *testing.T) {
	j, fence, barrier := journalFixture(t)
	before := barrier.calls
	if err := os.WriteFile(filepath.Join(j.home, "dir/new"), []byte("guest"), 0o600); err != nil {
		t.Fatal(err)
	}
	page, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil || len(page.Observations) != 1 {
		t.Fatalf("observe = %+v %v", page, err)
	}
	if barrier.calls != before {
		t.Fatalf("Observe stopped the workload %d times", barrier.calls-before)
	}
}

func TestMaximumNameMoveAndFailureRollbackOnDisk(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t)
	name := strings.Repeat("x", 255)
	other := strings.Repeat("é", 127) + "x"
	a, b := filepath.Join(dir, name), filepath.Join(dir, other)
	if err := os.WriteFile(a, []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("destination"), 0o644); err != nil {
		t.Fatal(err)
	}
	move := tree.Mutation{Op: tree.OpMove, From: name, Path: other}
	bad := tree.Mutation{Op: tree.OpMove, From: "absent", Path: "unfinished"}
	if err := applyHome(store, dir, tree.Batch{Mutations: []tree.Mutation{move, bad}}); err == nil {
		t.Fatal("invalid operation did not roll back")
	}
	for path, want := range map[string]string{a: "source", b: "destination"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("rollback file = %q, %v", got, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("temporary entries survived rollback: %v, %v", entries, err)
	}
	if err := applyHome(store, dir, tree.Batch{Mutations: []tree.Mutation{move}}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(b); err != nil || string(got) != "source" {
		t.Fatalf("move over existing = %q, %v", got, err)
	}
	if err := applyHome(store, dir, tree.Batch{Mutations: []tree.Mutation{{Op: tree.OpDelete, Path: other}}}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("entries after removing the moved name = %v, %v", entries, err)
	}
}
