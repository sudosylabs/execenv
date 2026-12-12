package isolated

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSingleMachineInventory(t *testing.T) {
	a, b, path := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "lock")
	l, err := ownInventory(path, a)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := ownInventory(path, b); err == nil {
		other.Close()
		t.Fatal("concurrent recovery allowed")
	}
	l.Close()
	if err := os.MkdirAll(filepath.Join(a, "grants", "active"), 0700); err != nil {
		t.Fatal(err)
	}
	if other, err := ownInventory(path, b); err == nil {
		other.Close()
		t.Fatal("another inventory took over after crash")
	}
	again, err := ownInventory(path, a)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}
