//go:build linux

package isolated

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompletedSnapshotPairReplacesPreviousAtomically(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "completed")
	dest := filepath.Join(root, "suspended")
	for dir, payload := range map[string]string{stage: "new", dest: "previous"} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{jailState, jailMemory} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := replaceSnapshot(stage, dest); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]string{stage: "previous", dest: "new"} {
		for _, name := range []string{jailState, jailMemory} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || string(data) != want {
				t.Fatalf("snapshot pair did not exchange together: %v", err)
			}
		}
	}
}
