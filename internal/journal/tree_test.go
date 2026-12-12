package journal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv/internal/content"
	"github.com/sudosylabs/execenv/internal/tree"
)

func TestApplyHomeFailureRestoresHome(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	store := testStore(t)
	if err := os.WriteFile(filepath.Join(home, "blocked"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := applyHome(store, home, tree.Batch{Mutations: []tree.Mutation{
		{Op: tree.OpReplace, Path: "blocked", Kind: tree.KindFile, Content: put(t, store, "new")},
		{Op: tree.OpCreate, Path: "blocked/nested.txt", Kind: tree.KindFile, Content: put(t, store, "nope")},
	}})
	if err == nil {
		t.Fatal("applyHome succeeded with a file parent")
	}
	got, err := os.ReadFile(filepath.Join(home, "blocked"))
	if err != nil || string(got) != "old" {
		t.Fatalf("home after failed apply = %q %v, want old", got, err)
	}
}

func TestApplyHomeReplaceDoesNotLeaveStash(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	store := testStore(t)
	if err := os.WriteFile(filepath.Join(home, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "guest.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := applyHome(store, home, tree.Batch{Mutations: []tree.Mutation{{Op: tree.OpReplace, Path: "a.txt", Kind: tree.KindFile, Content: put(t, store, "two")}}}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("home entries = %d, want a.txt and the untouched guest.txt", len(entries))
	}
	if got, err := os.ReadFile(filepath.Join(home, "guest.txt")); err != nil || string(got) != "hi" {
		t.Fatalf("guest file after apply = %q %v", got, err)
	}
}

// put stores body and names it.
func put(t *testing.T, store *content.Store, body string) content.Blob {
	t.Helper()
	blob, err := store.Put(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func applyHome(store *content.Store, home string, batch tree.Batch) error {
	return (&Journal{store: store, home: home}).commitHome(batch, nil)
}

func TestPrivateRollbackSurvivesNestedMoves(t *testing.T) {
	home := t.TempDir()
	store := testStore(t)
	if err := os.MkdirAll(filepath.Join(home, "dir/child"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"dir/child/deleted", "dir/child/replaced", "dir/child/overwritten"} {
		if err := os.WriteFile(filepath.Join(home, path), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	batch := tree.Batch{Mutations: []tree.Mutation{
		{Op: tree.OpDelete, Path: "dir/child/deleted"},
		{Op: tree.OpReplace, Path: "dir/child/replaced", Kind: tree.KindFile, Content: put(t, store, "new")},
		{Op: tree.OpCreate, Path: "dir/child/overwritten", Kind: tree.KindDirectory, Overwrite: true},
		{Op: tree.OpMove, From: "dir/child", Path: "dir/new"},
		{Op: tree.OpMove, From: "dir", Path: "moved"},
	}}
	if err := applyHome(store, home, batch); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadDir(filepath.Join(home, "moved/new"))
	if err != nil || len(got) != 2 || got[0].Name() != "overwritten" || !got[0].IsDir() || got[1].Name() != "replaced" {
		t.Fatalf("unexpected workspace entries: %v, %v", got, err)
	}
	stored, err := os.ReadDir(store.Dir())
	if err != nil || len(stored) != 1 || stored[0].IsDir() {
		t.Fatalf("private backups leaked: %v, %v", stored, err)
	}
}
