package procs

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
)

func TestRetainedReservationsAndRelease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		spec     execenv.ProcessSpec
		capacity int
	}{
		{"entries", execenv.ProcessSpec{Argv: []string{"true"}}, execenv.MaxRetainedProcesses},
		{"history", execenv.ProcessSpec{Argv: []string{"true"}, HistoryBytes: execenv.MaxHistoryBytes}, execenv.MaxRetainedHistoryBytes / (2 * execenv.MaxHistoryBytes)},
		{"screens", execenv.ProcessSpec{PTY: &execenv.Window{}}, execenv.MaxRetainedScreenCells / execenv.MaxWindowCells},
		{"metadata", execenv.ProcessSpec{Argv: []string{strings.Repeat("x", execenv.MaxProcessSpecBytes-1)}}, execenv.MaxRetainedSpecBytes / execenv.MaxProcessSpecBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(func(context.Context, execenv.ProcessSpec) (Backend, error) {
				p := newPipeProc()
				p.exit()
				return p, nil
			})
			var first execenv.ProcessInfo
			for i := range tc.capacity {
				spec := tc.spec
				spec.Tag = fmt.Sprintf("job-%d", i)
				info, err := m.Start(t.Context(), spec)
				if err != nil {
					t.Fatalf("entry %d: %v", i, err)
				}
				if i == 0 {
					first = info
				}
				a, err := m.Attach(spec.Tag, nil)
				if err != nil {
					t.Fatal(err)
				}
				if out, err := a.Next(t.Context()); err != nil || out.Kind != execenv.OutputExit {
					t.Fatalf("exit: %d, %v", out.Kind, err)
				}
				_ = a.Close()
			}
			spec := tc.spec
			spec.Tag = "overflow"
			if _, err := m.Start(t.Context(), spec); err != execenv.ErrBusy {
				t.Fatalf("over budget: %v", err)
			}
			all, err := m.List()
			if err != nil || len(all) != tc.capacity {
				t.Fatalf("retained %d, %v", len(all), err)
			}
			t.Logf("bounded at %d completed processes", len(all))
			if err := m.Release(t.Context(), first, nil); err != nil {
				t.Fatal(err)
			}
			if err := m.Release(t.Context(), first, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Start(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetentionIncludesReplacedAttachments(t *testing.T) {
	m := New(func(context.Context, execenv.ProcessSpec) (Backend, error) {
		p := newPipeProc()
		p.exit()
		return p, nil
	})
	spec := execenv.ProcessSpec{Tag: "reused", PTY: &execenv.Window{}}
	var held []execenv.Attachment
	defer func() {
		for _, a := range held {
			_ = a.Close()
		}
	}()
	for range execenv.MaxRetainedScreenCells / execenv.MaxWindowCells {
		if _, err := m.Start(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		a, err := m.Attach(spec.Tag, nil)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, a)
		if _, err := a.Next(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Start(t.Context(), spec); err != execenv.ErrBusy {
		t.Fatalf("pinned retention = %v", err)
	}
	_ = held[0].Close()
	if _, err := m.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
}

func TestWindowAndCommandLimits(t *testing.T) {
	m, _ := start(t, 0)
	for _, window := range []execenv.Window{{Cols: 513, Rows: 1}, {Rows: 513, Cols: 1}, {Cols: 256, Rows: 129}, {Cols: 65535, Rows: 65535}} {
		if err := execenv.ValidateProcessSpec(execenv.ProcessSpec{Tag: "job", PTY: &window}); err != execenv.ErrInvalid {
			t.Fatalf("invalid start window %+v: %v", window, err)
		}
		if err := m.Resize(t.Context(), "p", window); err != execenv.ErrInvalid {
			t.Fatalf("invalid resize %+v: %v", window, err)
		}
	}
	if err := execenv.ValidateProcessSpec(execenv.ProcessSpec{Tag: "job", Argv: []string{strings.Repeat("x", execenv.MaxProcessSpecBytes)}}); err != execenv.ErrInvalid {
		t.Fatalf("oversized command: %v", err)
	}
}
