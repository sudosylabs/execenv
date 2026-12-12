package execenvtest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
)

// CheckClosedGate verifies the error returned by new I/O on frozen,
// suspended, lost and revoked epochs, including after host recovery.
// Requests are well formed so input validation cannot hide a gate.
func CheckClosedGate(t *testing.T, v execenv.Env, f execenv.ProjectionFence, want error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, op := range []struct {
		name string
		call func() error
	}{
		{"stat", func() error { _, err := v.Stat(ctx, "file", false); return err }},
		{"list", func() error { _, err := v.List(ctx, "", 1, false); return err }},
		{"read", func() error {
			r, err := v.ReadFile(ctx, "file", 0)
			if r != nil {
				_ = r.Close()
			}
			return err
		}},
		{"transfer", func() error { _, err := v.TransferOffset(ctx, "stage"); return err }},
		{"export", func() error {
			r, err := v.Export(ctx, []string{"file"}, "")
			if r != nil {
				_ = r.Close()
			}
			return err
		}},
		{"write", func() error {
			_, err := v.WriteFile(ctx, f, "file", strings.NewReader("x"), execenv.WriteOptions{})
			return err
		}},
		{"directory", func() error { return v.MakeDirectory(ctx, f, "dir", false) }},
		{"move", func() error { return v.Move(ctx, f, "file", "other") }},
		{"remove", func() error { return v.Remove(ctx, f, "other", false) }},
		{"process", func() error { _, err := v.Process(ctx, "sh"); return err }},
		{"process list", func() error { _, err := v.ListProcesses(ctx); return err }},
		{"screen", func() error { _, err := v.Screen(ctx, "sh"); return err }},
		{"attachment", func() error {
			a, err := v.AttachProcess(ctx, "sh", nil)
			if a != nil {
				_ = a.Close()
			}
			return err
		}},
		{"start", func() error {
			_, err := v.Start(ctx, f, execenv.ProcessSpec{Tag: "late", Argv: []string{"true"}})
			return err
		}},
		{"input", func() error { _, err := v.WriteInput(ctx, f, "sh", 0, []byte("x")); return err }},
		{"process log", func() error { _, err := v.ObserveProcesses(ctx, f, 0, 1); return err }},
		{"upload", func() error { _, err := v.UploadProjectionContent(ctx, f, strings.NewReader("x")); return err }},
		{"journal", func() error { _, err := v.Observe(ctx, execenv.ObserveRequest{Fence: f, Limit: 1}); return err }},
		{"ports", func() error { _, err := v.ListPorts(ctx); return err }},
		{"connect", func() error {
			c, err := v.ConnectPort(ctx, f, 8080)
			if c != nil {
				_ = c.Close()
			}
			return err
		}},
		{"limits", func() error { return v.UpdateLimits(ctx, f, execenv.Limits{}) }},
	} {
		if err := op.call(); !errors.Is(err, want) {
			t.Errorf("%s returned %v, want %v", op.name, err, want)
		}
	}
}
