package memory

import (
	"context"
	"errors"
	"os"

	"testing"

	"github.com/sudosylabs/execenv"
)

func TestCloseOwnsOnlyAutomaticStorage(t *testing.T) {
	for _, dir := range []string{"", t.TempDir()} {
		h, err := New(Config{WorkDir: dir, Images: []execenv.Image{"default"}})
		if err != nil {
			t.Fatal(err)
		}
		spec := execenv.Spec{ID: "kept", Image: "default"}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := h.Ensure(ctx, spec); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if _, err := h.Ensure(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Ensure(t.Context(), execenv.Spec{ID: "bad", Image: "missing"}); err == nil {
			t.Fatal("missing image")
		}
		for range 2 {
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.Ensure(t.Context(), spec); !errors.Is(err, execenv.ErrClosed) {
			t.Fatalf("ensure after close: %v", err)
		}
		if _, err := h.Seeds(t.Context()); !errors.Is(err, execenv.ErrClosed) {
			t.Fatalf("seeds after close: %v", err)
		}
		if dir == "" {
			if _, err := os.Stat(h.workDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("owned storage retained")
			}
		} else {
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 || files[0].Name() != "seeds" {
				t.Fatalf("caller-owned storage: %v %v", files, err)
			}
		}
	}
}
