package procs

import (
	"context"
	"fmt"
	"runtime"
	"testing"

	"github.com/sudosylabs/execenv"
)

// Run with -benchtime=1x. Measure manager history and bookkeeping with
// a synthetic backend. Guest screens and OS resources are out of scope.
func BenchmarkRetainedProcessChurn(b *testing.B) {
	const slots = execenv.MaxRetainedScreenCells / execenv.MaxWindowCells
	payload := make([]byte, 64<<10)
	for b.Loop() {
		var current *pipeProc
		m := New(func(context.Context, execenv.ProcessSpec) (Backend, error) {
			current = newPipeProc()
			return current, nil
		})
		heap := func() uint64 {
			runtime.GC()
			runtime.GC()
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			return mem.HeapAlloc
		}
		baseline := heap()
		var history [slots]execenv.ProcessInfo
		for cycle := range 10 {
			for i, old := range history {
				if cycle > 0 {
					if err := m.Release(b.Context(), old, nil); err != nil {
						b.Fatal(err)
					}
				}
				spec := execenv.ProcessSpec{Tag: fmt.Sprintf("job-%d-%d", cycle, i), PTY: &execenv.Window{}, HistoryBytes: int64(len(payload))}
				info, err := m.Start(b.Context(), spec)
				if err != nil {
					b.Fatal(err)
				}
				history[i] = info
				if _, err := current.w.Write(payload); err != nil {
					b.Fatal(err)
				}
				current.exit()
				a, err := m.Attach(spec.Tag, nil)
				if err != nil {
					b.Fatal(err)
				}
				bytes := 0
				for {
					event, err := a.Next(b.Context())
					if err != nil {
						b.Fatal(err)
					}
					if event.Kind == execenv.OutputExit {
						break
					}
					if event.Kind != execenv.OutputData || event.Offset != uint64(bytes) {
						b.Fatal("unexpected output gap")
					}
					bytes += len(event.Data)
				}
				if err := a.Close(); err != nil || bytes != len(payload) {
					b.Fatalf("drained %d bytes: %v", bytes, err)
				}
			}
			if _, err := m.Start(b.Context(), execenv.ProcessSpec{Tag: "overflow", PTY: &execenv.Window{}}); err != execenv.ErrBusy {
				b.Fatalf("overflow returned %v", err)
			}
			if cycle == 0 || cycle == 9 {
				if got, err := m.List(); err != nil || len(got) != slots {
					b.Fatalf("retained %d: %v", len(got), err)
				}
				retained := heap()
				runtime.KeepAlive(m)
				b.ReportMetric(float64(retained)-float64(baseline), fmt.Sprintf("cycle%d-live-B", cycle+1))
			}
		}
	}
}
