//go:build linux || darwin

package journal

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/faulttest"
	"github.com/sudosylabs/execenv/internal/tree"
)

func seededRef(body string) *execenv.ContentReference {
	sum := sha256.Sum256([]byte(body))
	return &execenv.ContentReference{Size: int64(len(body)), Digest: hex.EncodeToString(sum[:])}
}

// Initializing a seeded workspace writes only what differs from the seed.
func TestInitializationReconcilesASeededWorkspace(t *testing.T) {
	home := t.TempDir()
	for name, body := range map[string]string{"src/main.py": "print('hi')", "stale.txt": "stale", "src/old.py": "old"} {
		full := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	seededInfo, err := os.Stat(filepath.Join(home, "src/main.py"))
	if err != nil {
		t.Fatal(err)
	}
	j := New(home, testStore(t), &testWriteBarrier{}, nil)
	t.Cleanup(j.Close)
	fence := execenv.ProjectionFence{ExecutionGrantID: "grant", EnvironmentEpoch: "epoch", FenceRevision: 1}
	added, err := testUpload(t, j, fence, "added")
	if err != nil {
		t.Fatal(err)
	}
	missing := execenv.ProjectionInitialization{Fence: fence, MutationID: "missing", Entries: []execenv.ProjectionEntry{
		{EntryID: "src", Kind: execenv.ProjectionDirectory, Path: "src"},
		{EntryID: "main", Kind: execenv.ProjectionFile, Path: "src/main.py", ContentVersion: "v1", Content: seededRef("other")},
	}}
	if _, err := j.Initialize(t.Context(), missing); !errors.Is(err, execenv.ErrMissingContent) {
		t.Fatalf("Initialize() with a body nobody has = %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "stale.txt")); err != nil {
		t.Fatal("a refused initialization changed the workspace")
	}
	request := execenv.ProjectionInitialization{Fence: fence, MutationID: "init", Entries: []execenv.ProjectionEntry{
		{EntryID: "src", Kind: execenv.ProjectionDirectory, Path: "src"},
		{EntryID: "main", Kind: execenv.ProjectionFile, Path: "src/main.py", ContentVersion: "v1", Content: seededRef("print('hi')")},
		{EntryID: "added", Kind: execenv.ProjectionFile, Path: "src/added.txt", ContentVersion: "v1", Content: &added},
	}}
	if _, err := j.Initialize(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"stale.txt", "src/old.py"} {
		if _, err := os.Stat(filepath.Join(home, gone)); !os.IsNotExist(err) {
			t.Fatalf("%s survived initialization: %v", gone, err)
		}
	}
	if body, err := os.ReadFile(filepath.Join(home, "src/added.txt")); err != nil || string(body) != "added" {
		t.Fatalf("uploaded file = %q, %v", body, err)
	}
	after, err := os.Stat(filepath.Join(home, "src/main.py"))
	if err != nil || !os.SameFile(seededInfo, after) || !after.ModTime().Equal(seededInfo.ModTime()) {
		t.Fatal("a seeded file that matched was rewritten")
	}
	if page, err := j.Observe(t.Context(), fence, 0, 128); err != nil || len(page.Observations) != 0 {
		t.Fatalf("Observe() after initialization = %+v, %v", page, err)
	}
}

func TestInitializationQuotaRestoresSeedAndAllowsRetry(t *testing.T) {
	// One obsolete file, a directory and two placements, then ownership.
	for n := 1; n <= 5; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			home := t.TempDir()
			for _, name := range []string{"obsolete", "replaced", "kept"} {
				if err := os.WriteFile(filepath.Join(home, name), []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var faults faulttest.Schedule
			faults.Fail("install", n, syscall.ENOSPC)
			barrier := &testWriteBarrier{}
			j := New(home, testStore(t), barrier, func(name string) error {
				if filepath.Base(name) == "kept" {
					if err := os.Chmod(name, 0644); err != nil {
						return err
					}
					return faults.Hit("install")
				}
				return nil
			})
			defer j.Close()
			j.afterDisk = func(tree.Mutation) error { return faults.Hit("install") }
			fence := execenv.ProjectionFence{ExecutionGrantID: "grant", EnvironmentEpoch: "epoch", FenceRevision: 1}
			ref, err := testUpload(t, j, fence, "new")
			if err != nil {
				t.Fatal(err)
			}
			request := execenv.ProjectionInitialization{Fence: fence, MutationID: "init", Entries: []execenv.ProjectionEntry{
				{EntryID: "dir", Path: "dir", Kind: execenv.ProjectionDirectory},
				{EntryID: "file", Path: "dir/file", Kind: execenv.ProjectionFile, Content: &ref, ContentVersion: "v1"},
				{EntryID: "kept", Path: "kept", Kind: execenv.ProjectionFile, Content: seededRef("original"), ContentVersion: "v1"},
				{EntryID: "replaced", Path: "replaced", Kind: execenv.ProjectionFile, Content: &ref, ContentVersion: "v1"},
			}}
			if _, err := j.Initialize(t.Context(), request); !errors.Is(err, execenv.ErrQuota) || barrier.poisoned || j.Initialized() {
				t.Fatalf("error %v, poisoned %v, initialized %v", err, barrier.poisoned, j.Initialized())
			}
			entries, err := os.ReadDir(home)
			if err != nil || len(entries) != 3 {
				t.Fatalf("workspace changed: %v, %v", entries, err)
			}
			for _, name := range []string{"obsolete", "replaced", "kept"} {
				full := filepath.Join(home, name)
				if b, err := os.ReadFile(full); err != nil || string(b) != "original" {
					t.Fatalf("lost %s: %v", name, err)
				}
				if info, err := os.Stat(full); err != nil || info.Mode().Perm() != 0600 {
					t.Fatalf("mode changed on %s: %v", name, err)
				}
			}
			if _, err := j.Initialize(t.Context(), request); err != nil {
				t.Fatalf("clean retry: %v", err)
			}
		})
	}
}

func TestFailedRollbackNeverReportsCleanQuota(t *testing.T) {
	j, _, barrier := journalFixture(t)
	j.afterDisk = func(tree.Mutation) error {
		entries, err := os.ReadDir(j.store.Dir())
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.IsDir() {
				if err := os.Rename(filepath.Join(j.store.Dir(), e.Name()), filepath.Join(j.store.Dir(), "unreachable")); err != nil {
					t.Fatal(err)
				}
			}
		}
		return syscall.ENOSPC
	}
	err := barrier.Stopped(t.Context(), func() error {
		return j.commitHome(tree.Batch{Mutations: []tree.Mutation{{Op: tree.OpDelete, Path: "dir/file"}}}, nil)
	})
	if !errors.Is(err, execenv.ErrUnavailable) || errors.Is(err, execenv.ErrQuota) || !barrier.poisoned {
		t.Fatalf("rollback: %v, poisoned %v", err, barrier.poisoned)
	}
}
