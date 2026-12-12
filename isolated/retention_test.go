package isolated

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
)

func retentionCycles(t *testing.T) int {
	t.Helper()
	raw := os.Getenv("EXECENV_JOURNAL_CYCLES")
	if raw == "" {
		t.Skip("set EXECENV_JOURNAL_CYCLES for the observation retention run")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 32767 {
		t.Fatal("choose 1 to 32767 cycles within the epoch receipt budget")
	}
	return n
}

func TestJournalRetentionCycles(t *testing.T) {
	cycles := retentionCycles(t)
	h := testHost(t, func() error { return nil }, &recordingLauncher{})
	runJournalCycles(t, h, cycles, func(i int) {
		// Allow unused scratch buffers to leave sync.Pool victim caches.
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		t.Logf("cycles=%d heap_bytes=%d objects=%d", i, stats.HeapAlloc, stats.HeapObjects)
	})
}

// Exercise move confirmations, overwrites and acknowledgement on a
// populated tree. Only compact confirmation and receipt history may
// survive acknowledgement. No path or body enters the measurements.
func runJournalCycles(t *testing.T, h *Host, cycles int, sample func(int)) {
	t.Helper()
	ctx := t.Context()
	env, err := h.Ensure(ctx, execenv.Spec{ID: "retention", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	upload := func() *execenv.ContentReference {
		ref, err := env.UploadProjectionContent(ctx, fence, strings.NewReader("baseline"))
		if err != nil {
			t.Fatal(err)
		}
		return &ref
	}
	dir, to := "before", "after"
	version := execenv.Version("v0")
	entries := []execenv.ProjectionEntry{
		{EntryID: "dir", Path: dir, Kind: execenv.ProjectionDirectory},
		{EntryID: "file", Path: dir + "/file", Kind: execenv.ProjectionFile, Content: upload(), ContentVersion: version},
	}
	count := 2000
	if raw := os.Getenv("EXECENV_JOURNAL_ENTRIES"); raw != "" {
		count, err = strconv.Atoi(raw)
		if err != nil || count < 1 || count > 8192 {
			t.Fatal("choose 1 to 8192 directory entries")
		}
	}
	t.Logf("directories=%d planned_cycles=%d", count, cycles)
	for i := range count {
		id := fmt.Sprintf("d-%d", i)
		entries = append(entries, execenv.ProjectionEntry{EntryID: id, Path: dir + "/" + id, Kind: execenv.ProjectionDirectory})
	}
	if _, err := env.InitializeProjection(ctx, execenv.ProjectionInitialization{Fence: fence, MutationID: "init", Entries: entries}); err != nil {
		t.Fatal(err)
	}
	var ack, cursor uint64
	var identity string
	observe := func() execenv.ObservationPage {
		page, err := env.Observe(ctx, execenv.ObserveRequest{Fence: fence, After: ack, Limit: 128})
		if err != nil || page.AcknowledgedHostCursor != ack || page.HostCursor != ack+uint64(len(page.Observations)) {
			t.Fatalf("journal continuity at cursor %d: %v", cursor, err)
		}
		return page
	}
	commit := func(m execenv.ProjectionMutation, hostCursor uint64) execenv.ProjectionReceipt {
		r, err := env.ApplyProjection(ctx, execenv.ProjectionApply{Fence: fence, MutationID: fmt.Sprintf("m-%d", cursor), FromWorkspaceCursor: cursor, ThroughWorkspaceCursor: cursor + 1, ExpectedHostCursor: hostCursor, Mutations: []execenv.ProjectionMutation{m}})
		if err != nil || r.AppliedWorkspaceCursor != cursor+1 || r.HostCursor != hostCursor {
			t.Fatalf("apply at cursor %d: %v", cursor, err)
		}
		cursor++
		return r
	}
	acknowledge := func(through uint64) {
		if err := env.AcknowledgeObservations(ctx, fence, through); err != nil {
			t.Fatal(err)
		}
		ack = through
	}
	sample(0)
	for i := 1; i <= cycles; i++ {
		if err := env.Move(ctx, fence, dir, to); err != nil {
			t.Fatal(err)
		}
		page := observe()
		if len(page.Observations) != 1 || page.Observations[0].Operation != execenv.ObservationMove {
			t.Fatal("subtree move did not retain one identity")
		}
		if i == 1 {
			identity = page.Observations[0].NodeIdentity
		}
		if identity == "" || page.Observations[0].NodeIdentity != identity {
			t.Fatal("move changed directory identity")
		}
		m := execenv.ProjectionMutation{JournalCursor: cursor + 1, Operation: execenv.ProjectionMove, EntryID: "dir", Kind: execenv.ProjectionDirectory, Path: dir, DestinationPath: to}
		binding := execenv.ObservationProjection{Fence: fence, HostSequence: page.HostCursor, Mutation: m}
		if err := env.ConfirmObservationProjection(ctx, binding); err != nil {
			t.Fatal(err)
		}
		acknowledge(page.HostCursor)
		commit(m, ack)
		if err := env.ConfirmObservationProjection(ctx, binding); err != nil {
			t.Fatal("confirmation replay failed")
		}
		dir, to = to, dir
		if _, err := env.WriteFile(ctx, fence, dir+"/file", strings.NewReader("guest"), execenv.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		page = observe()
		next := execenv.Version(fmt.Sprintf("v%d", i))
		r := commit(execenv.ProjectionMutation{JournalCursor: cursor + 1, Operation: execenv.ProjectionWrite, Overwrite: true, EntryID: "file", Kind: execenv.ProjectionFile, Path: dir + "/file", ExpectedContentVersion: version, ResultingContentVersion: next, Content: upload()}, page.HostCursor)
		if len(r.Discarded) == 0 || len(r.Discarded) != len(page.Observations) {
			t.Fatal("overwrite lost a retained event")
		}
		acknowledge(page.HostCursor)
		if page := observe(); len(page.Observations) != 0 {
			t.Fatal("unexpected observation after acknowledgement")
		}
		version = next
		if i%max(1, cycles/10) == 0 || i == cycles {
			sample(i)
		}
	}
}
