// Package testhost provides test-scoped host storage and retirement.
package testhost

import (
	"testing"

	"github.com/sudosylabs/execenv/memory"
)

func New(t testing.TB, cfg memory.Config) (*memory.Host, error) {
	t.Helper()
	if cfg.WorkDir == "" {
		cfg.WorkDir = t.TempDir()
	}
	h, err := memory.New(cfg)
	if err == nil {
		t.Cleanup(func() {
			if err := h.Close(); err != nil {
				t.Errorf("retiring memory host: %v", err)
			}
		})
	}
	return h, err
}
