//go:build linux || darwin

package journal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sudosylabs/execenv"
)

type fakeWatcher struct {
	paths   []string
	all     bool
	writers map[string]string
}

func (w *fakeWatcher) Take() Changes {
	taken := Changes{Paths: w.paths, All: w.all, Writers: w.writers}
	w.paths, w.all, w.writers = nil, false, nil
	return taken
}

// With a watcher, Observe reads only the paths it names, and nothing when
// it names none.
func TestObserveReadsOnlyWhatTheWatcherNames(t *testing.T) {
	j, fence, _ := journalFixture(t)
	w := &fakeWatcher{}
	j.Watch(w)
	if _, err := j.Observe(t.Context(), fence, 0, 128); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dir/named.txt", "dir/unnamed.txt"} {
		if err := os.WriteFile(filepath.Join(j.home, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	page, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil || len(page.Observations) != 0 {
		t.Fatalf("Observe() read though the watcher named nothing: %+v %v", page, err)
	}
	w.paths = []string{"dir/named.txt"}
	page, err = j.Observe(t.Context(), fence, 0, 128)
	if err != nil || len(page.Observations) != 1 || page.Observations[0].Path != "dir/named.txt" {
		t.Fatalf("Observe() of one named path = %+v %v", page, err)
	}
	// When the watcher cannot say, the whole workspace is walked.
	w.all = true
	page, err = j.Observe(t.Context(), fence, 0, 128)
	if err != nil || len(page.Observations) != 2 || page.Observations[1].Path != "dir/unnamed.txt" {
		t.Fatalf("Observe() after an unnamed change = %+v %v", page, err)
	}
}

// Each change names the tag the watcher gave its path's last writer; a
// move names its renamer, seen at the new name.
func TestObservationsNameTheWatchersWriters(t *testing.T) {
	j, fence, _ := journalFixture(t)
	w := &fakeWatcher{}
	j.Watch(w)
	if _, err := j.Observe(t.Context(), fence, 0, 128); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(j.home, "dir/new.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(j.home, "dir/file"), filepath.Join(j.home, "dir/moved")); err != nil {
		t.Fatal(err)
	}
	w.all = true
	w.writers = map[string]string{"dir/new.txt": "build", "dir/file": "shell", "dir/moved": "editor"}
	page, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil || len(page.Observations) != 2 {
		t.Fatalf("Observe() = %+v %v", page, err)
	}
	for _, event := range page.Observations {
		want := map[string]string{"dir/new.txt": "build", "dir/file": "editor"}[event.Path]
		if event.ProcessTag != want {
			t.Fatalf("%s %s names %q, want %q", event.Operation, event.Path, event.ProcessTag, want)
		}
	}
}

func TestApplyReconcilesSilentMappedWrite(t *testing.T) {
	for _, mode := range []string{"silent", "delayed", "overflow", "reported", "parent-move"} {
		t.Run(mode, func(t *testing.T) {
			j, fence, barrier := journalFixture(t)
			w := &fakeWatcher{}
			j.Watch(w)
			if _, err := j.Observe(t.Context(), fence, 0, 128); err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(j.home, "dir/file")
			f, err := os.OpenFile(name, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			data, err := unix.Mmap(int(f.Fd()), 0, 4, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Munmap(data)
			copy(data, "edit")
			w.all = mode == "overflow"
			if mode == "reported" {
				w.paths = []string{"dir/file"}
			}
			ref, err := testUpload(t, j, fence, "projected")
			if err != nil {
				t.Fatal(err)
			}
			m := execenv.ProjectionMutation{JournalCursor: 11, EntryID: "file", Kind: execenv.ProjectionFile, Operation: execenv.ProjectionWrite, Path: "dir/file", ExpectedContentVersion: "v1", ResultingContentVersion: "v2", Content: &ref}
			if mode == "parent-move" {
				m = execenv.ProjectionMutation{JournalCursor: 11, EntryID: "dir", Kind: execenv.ProjectionDirectory, Operation: execenv.ProjectionMove, Path: "dir", DestinationPath: "moved"}
			}
			req := execenv.ProjectionApply{Fence: fence, MutationID: "next", FromWorkspaceCursor: 10, ThroughWorkspaceCursor: 11, Mutations: []execenv.ProjectionMutation{m}}
			if _, err := j.Apply(t.Context(), req); !errors.Is(err, execenv.ErrConflict) || barrier.poisoned {
				t.Fatalf("Apply: %v, poisoned %v", err, barrier.poisoned)
			}
			if b, err := os.ReadFile(name); err != nil || string(b) != "edit" {
				t.Fatalf("lost edit: %v", err)
			}
			if mode == "delayed" {
				w.paths = []string{"dir/file"}
			}
			page, err := j.Observe(t.Context(), fence, 0, 128)
			if err != nil || page.HostCursor != 1 || len(page.Observations) != 1 || page.Observations[0].Path != "dir/file" {
				t.Fatalf("reconciliation: %+v, %v", page, err)
			}
		})
	}
}

func TestApplyCapturesOnlyDirtyAndProtectedRoots(t *testing.T) {
	j, fence, _ := journalFixture(t)
	w := &fakeWatcher{}
	j.Watch(w)
	if _, err := j.Observe(t.Context(), fence, 0, 128); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"unrelated", "reported", "dir/file"} {
		if err := os.WriteFile(filepath.Join(j.home, path), []byte("guest edit"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	w.paths = []string{"reported"}
	move := execenv.ProjectionMutation{JournalCursor: 11, EntryID: "dir", Kind: execenv.ProjectionDirectory, Operation: execenv.ProjectionMove, Path: "dir", DestinationPath: "moved"}
	req := execenv.ProjectionApply{Fence: fence, MutationID: "next", FromWorkspaceCursor: 10, ThroughWorkspaceCursor: 11, Mutations: []execenv.ProjectionMutation{move}}
	if _, err := j.Apply(t.Context(), req); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("missed edit: %v", err)
	}
	page, err := j.Observe(t.Context(), fence, 0, 128)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, ev := range page.Observations {
		seen[ev.Path] = true
	}
	if len(seen) != 2 || !seen["reported"] || !seen["dir/file"] {
		t.Fatalf("paths captured by Apply: %v", seen)
	}
	w.all = true
	page, err = j.Observe(t.Context(), fence, page.HostCursor, 128)
	if err != nil || len(page.Observations) != 1 || page.Observations[0].Path != "unrelated" {
		t.Fatalf("full walk: %+v %v", page, err)
	}
}
