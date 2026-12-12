package procs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
)

type replayProc struct {
	*pipeProc
	first uint64
}

func (p *replayProc) OutputBase() map[execenv.Stream]uint64 {
	return map[execenv.Stream]uint64{execenv.StreamPTY: p.first}
}

// The reference transcript starts at the offset listed before reconnect.
// The guest may roll forward before the stream opens, then the host may
// lose more bytes while replaying into its own smaller history.
func FuzzRecoveredOutputTranscript(f *testing.F) {
	f.Add([]byte{}, []byte{}, uint64(0), uint16(0), uint16(0), uint64(0))
	f.Add([]byte("0123456789abcdef"), []byte{1, 2, 0, 5}, uint64(7), uint16(5), uint16(3), uint64(12))
	f.Add([]byte("lost"), []byte{0}, uint64(1<<40), uint16(4), uint16(4), uint64(1))
	f.Add(bytes.Repeat([]byte{0, 255, 1, 2}, 9000), []byte{}, uint64(math.MaxUint64), uint16(34000), uint16(57), uint64(1500))
	f.Fuzz(func(t *testing.T, data, chunks []byte, start uint64, history, gap uint16, cursor uint64) {
		data = data[:min(len(data), 64<<10)]
		size := uint64(len(data))
		start = min(start, math.MaxUint64-size-1)
		end := start + size
		available := start + uint64(gap)%(size+1)
		limit := max(uint64(history), 1)
		first := end - min(end-available, limit)

		p := &replayProc{newPipeProc(), available}
		defer p.out.Close()
		go func() {
			defer p.exit()
			rest := data[available-start:]
			for i := 0; len(rest) > 0; i++ {
				n := len(rest)
				if len(chunks) > 0 {
					n = min(n, 1+int(chunks[i%len(chunks)]))
				}
				if _, err := p.w.Write(rest[:n]); err != nil {
					return
				}
				rest = rest[n:]
			}
		}()
		position := func(at uint64) map[execenv.Stream]uint64 { return map[execenv.Stream]uint64{execenv.StreamPTY: at} }
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		m := New(nil)
		adoption := Adopted{
			Spec: execenv.ProcessSpec{Tag: "p", PTY: &execenv.Window{}, HistoryBytes: int64(limit)},
			Info: execenv.ProcessInfo{Tag: "p", PID: p.PID(), Running: true, Output: position(end)},
			From: position(start),
		}
		if err := m.AdoptContext(ctx, adoption, p); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Attach("p", position(end+1)); !errors.Is(err, execenv.ErrInvalid) {
			t.Fatalf("future offset: %v", err)
		}
		for _, at := range []uint64{0, start, available, first, start + cursor%(size+1), end} {
			a, err := m.Attach("p", position(at))
			if err != nil {
				t.Fatalf("attach at %d: %v", at, err)
			}
			if at < first {
				ev, err := a.Next(ctx)
				if err != nil || ev.Kind != execenv.OutputTruncated || ev.Stream != execenv.StreamPTY || ev.Offset != at || ev.To != first {
					t.Fatalf("expected truncation [%d,%d), got kind %v [%d,%d), err %v", at, first, ev.Kind, ev.Offset, ev.To, err)
				}
				at = first
			}
			for at < end {
				ev, err := a.Next(ctx)
				n := uint64(len(ev.Data))
				if err != nil || ev.Kind != execenv.OutputData || ev.Stream != execenv.StreamPTY || ev.Offset != at ||
					n == 0 || n > end-at || !bytes.Equal(ev.Data, data[at-start:at-start+n]) {
					t.Fatalf("replay mismatch at %d of %d, kind %v, offset %d, length %d, err %v", at, end, ev.Kind, ev.Offset, n, err)
				}
				at += n
			}
			if ev, err := a.Next(ctx); err != nil || ev.Kind != execenv.OutputExit || ev.Exit.Signal != 9 {
				t.Fatalf("missing terminal exit: %v, %v", ev.Kind, err)
			}
			if _, err := a.Next(ctx); err != io.EOF {
				t.Fatalf("after exit: %v", err)
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})
}
