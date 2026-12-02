package isolated

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/archive"
	"github.com/sudosylabs/execenv/internal/seed"
)

func TestSeedStagingQuotaLeavesExistingGrantUsable(t *testing.T) {
	h := testHost(t, func() error { return nil }, &recordingLauncher{})
	seeds, err := seed.Open(filepath.Join(h.cfg.WorkDir, "seeds"), seed.Budget{Bytes: 2, Entries: 1})
	if err != nil {
		t.Fatal(err)
	}
	h.seeds = seeds
	env, err := h.Ensure(t.Context(), execenv.Spec{ID: "existing", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	var body bytes.Buffer
	w, err := archive.NewWriter(&body, archive.CodecGzip)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.File("synthetic", false, 3, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	digest, err := w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.PutSeed(t.Context(), digest, &body); !errors.Is(err, execenv.ErrQuota) {
		t.Fatalf("seed upload = %v", err)
	}
	if _, err := env.WriteFile(t.Context(), fence, "existing.txt", strings.NewReader("still usable"), execenv.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
}
