package guesttree

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIdentityDoesNotFollowReplacement(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "entry")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	listed, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "entry", "replacement")
	gone, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := physicalIdentity(name, gone); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unlinked listing = %v", err)
	}
	// The open descriptor prevents inode reuse. A fallback probe that
	// sees the new inode must invalidate the old listing.
	if _, err := birthIdentity(name, listed.Sys().(*syscall.Stat_t)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replacement during statx = %v", err)
	}
}
