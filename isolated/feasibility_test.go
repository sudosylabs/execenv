package isolated

import (
	"errors"
	"testing"

	"github.com/sudosylabs/execenv"
)

func TestMachineResourceGranularity(t *testing.T) {
	cfg := Config{WorkDir: t.TempDir(), Capacity: execenv.DefaultGrant.Times(64), Images: []Image{writeCatalogImage(t, t.TempDir(), "default", "root")}}
	cfg.Capacity.MemoryBytes++
	l := &recordingLauncher{}
	h, err := configuredHost(cfg, func() error { return nil }, l, &recordingAttacher{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.lock.Close()
	report, err := h.Ready(t.Context())
	if err != nil || report.GrantMax.CPUMillis != 32000 || report.GrantMax.MemoryBytes != cfg.Capacity.MemoryBytes-1 {
		t.Fatalf("effective max: %+v %v", report.GrantMax, err)
	}
	spec := execenv.Spec{ID: "wide", Image: "default", Resources: execenv.DefaultGrant}
	spec.Resources.CPUMillis = 32001
	if _, err := h.Ensure(t.Context(), spec); !errors.Is(err, execenv.ErrCapacity) {
		t.Fatalf("oversized CPU: %v", err)
	}
	spec.Resources.CPUMillis--
	spec.Resources.MemoryBytes++
	if _, err := h.Ensure(t.Context(), spec); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("memory truncated: %v", err)
	}
	if l.starts != 0 {
		t.Fatal("infeasible launch attempted")
	}
	spec.Resources.MemoryBytes--
	v, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Revoke(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg.Defaults = spec.Resources
	cfg.Defaults.MemoryBytes++
	if _, err := machinePool(&cfg); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("default truncated: %v", err)
	}
}
