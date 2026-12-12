package procs

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
)

// pipeProc is a backend whose output the test writes.
type pipeProc struct {
	out        *io.PipeReader
	w          *io.PipeWriter
	in         bytes.Buffer
	inputLimit int
	mu         sync.Mutex
	done       chan struct{}
	once       sync.Once
}

func newPipeProc() *pipeProc {
	r, w := io.Pipe()
	return &pipeProc{out: r, w: w, done: make(chan struct{})}
}

func (p *pipeProc) OutputBase() map[execenv.Stream]uint64 { return nil }

func (p *pipeProc) Streams() map[execenv.Stream]io.Reader {
	return map[execenv.Stream]io.Reader{execenv.StreamPTY: p.out}
}
func (p *pipeProc) WriteInput(_ context.Context, offset uint64, b []byte) (execenv.InputWrite, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var err error
	if p.inputLimit > 0 && len(b) > p.inputLimit {
		b = b[:p.inputLimit]
		err = io.ErrShortWrite
	}
	n, _ := p.in.Write(b)
	return execenv.InputWrite{From: offset, To: offset + uint64(n)}, err
}
func (p *pipeProc) CloseInput() error                            { return nil }
func (p *pipeProc) Resize(context.Context, execenv.Window) error { return nil }
func (p *pipeProc) Signal(execenv.Signal) error                  { p.exit(); return nil }
func (p *pipeProc) Wait() (execenv.ExitStatus, time.Time, error) {
	<-p.done
	return execenv.ExitStatus{Signal: 9}, time.Time{}, nil
}
func (p *pipeProc) Started() time.Time { return time.Time{} }
func (p *pipeProc) PID() int           { return 1 }
func (p *pipeProc) Screen(context.Context) (execenv.Screen, error) {
	return execenv.Screen{Offset: 1}, nil
}
func (p *pipeProc) exit() {
	p.once.Do(func() { _ = p.w.Close(); close(p.done) })
}

func start(t *testing.T, history int64) (*Manager, *pipeProc) {
	t.Helper()
	p := newPipeProc()
	m := New(func(context.Context, execenv.ProcessSpec) (Backend, error) { return p, nil })
	if _, err := m.Start(t.Context(), execenv.ProcessSpec{Tag: "p", PTY: &execenv.Window{}, HistoryBytes: history}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.exit)
	return m, p
}

func waitOutput(t *testing.T, m *Manager, total uint64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, _ := m.Process("p"); info.Output[execenv.StreamPTY] >= total {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("output never reached %d", total)
}

// A reader behind the history is told what it lost, then reads on from
// the oldest byte held, by absolute offset.
func TestHistoryTruncatesByAbsoluteOffset(t *testing.T) {
	m, p := start(t, 8)
	if _, err := p.w.Write([]byte("0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, m, 16)
	a, err := m.Attach("p", map[execenv.Stream]uint64{execenv.StreamPTY: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ev, err := a.Next(t.Context())
	if err != nil || ev.Kind != execenv.OutputTruncated || ev.Offset != 2 || ev.To != 8 {
		t.Fatalf("first event = %+v, %v; want truncation 2..8", ev, err)
	}
	var got strings.Builder
	for got.Len() < 8 {
		ev, err := a.Next(t.Context())
		if err != nil || ev.Kind != execenv.OutputData || ev.Offset != 8+uint64(got.Len()) {
			t.Fatalf("data = %+v, %v", ev, err)
		}
		got.Write(ev.Data)
	}
	if got.String() != "89abcdef" {
		t.Fatalf("held = %q", got.String())
	}
	p.exit()
	if ev, err := a.Next(t.Context()); err != nil || ev.Kind != execenv.OutputExit || ev.Exit.Signal != 9 {
		t.Fatalf("exit = %+v, %v", ev, err)
	}
	if _, err := a.Next(t.Context()); err != io.EOF {
		t.Fatalf("after exit = %v, want io.EOF", err)
	}
}

// Input overlapping what was taken is dropped; a gap is a conflict.
func TestInputIsTakenOnceByOffset(t *testing.T) {
	m, p := start(t, 0)
	if got, err := m.WriteInput(t.Context(), "p", 0, []byte("abc")); err != nil || got != (execenv.InputWrite{From: 0, To: 3}) {
		t.Fatalf("first = %+v, %v, want [0, 3), nil", got, err)
	}
	if got, err := m.WriteInput(t.Context(), "p", 1, []byte("bcde")); err != nil || got != (execenv.InputWrite{From: 3, To: 5}) {
		t.Fatalf("overlap = %+v, %v, want [3, 5), nil", got, err)
	}
	if got, err := m.WriteInput(t.Context(), "p", 9, []byte("x")); err != execenv.ErrConflict || got != (execenv.InputWrite{From: 5, To: 5}) {
		t.Fatalf("gap = %+v, %v, want [5, 5), ErrConflict", got, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.in.String() != "abcde" {
		t.Fatalf("taken = %q", p.in.String())
	}
}

func TestInputReportsPartialWriteOnError(t *testing.T) {
	m, p := start(t, 0)
	p.inputLimit = 2
	if _, err := m.WriteInput(t.Context(), "p", 0, []byte("ab")); err != nil {
		t.Fatal(err)
	}
	data := []byte("XXcde")
	if got, err := m.WriteInput(t.Context(), "p", 0, data); err != io.ErrShortWrite || got != (execenv.InputWrite{From: 2, To: 4}) {
		t.Fatalf("partial write = %+v, %v, want [2, 4), ErrShortWrite", got, err)
	}
	if got, err := m.WriteInput(t.Context(), "p", 0, data); err != nil || got != (execenv.InputWrite{From: 4, To: 5}) {
		t.Fatalf("retry = %+v, %v, want [4, 5), nil", got, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if got := p.in.String(); got != "abcde" {
		t.Fatalf("taken = %q, want abcde", got)
	}
}

// Ending the manager fails readers with the cause, not an exit.
func TestEndFailsReadersWithTheCause(t *testing.T) {
	m, _ := start(t, 0)
	a, err := m.Attach("p", nil)
	if err != nil {
		t.Fatal(err)
	}
	m.End(execenv.ErrLost)
	if _, err := a.Next(t.Context()); err != execenv.ErrLost {
		t.Fatalf("Next after End = %v, want ErrLost", err)
	}
	if _, err := m.Process("p"); err != execenv.ErrLost {
		t.Fatalf("Process after End = %v, want ErrLost", err)
	}
}

func TestScreenWaitsForHistory(t *testing.T) {
	m, p := start(t, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := m.Screen(ctx, "p"); err != context.DeadlineExceeded {
		t.Fatalf("screen ahead of history = %v", err)
	}
	if _, err := p.w.Write([]byte("ab")); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, m, 2)
	p.exit()
	screen, err := m.Screen(t.Context(), "p")
	if err != nil {
		t.Fatal(err)
	}
	a, err := m.Attach("p", map[execenv.Stream]uint64{execenv.StreamPTY: screen.Offset})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if ev, err := a.Next(t.Context()); err != nil || ev.Offset != 1 || string(ev.Data) != "b" {
		t.Fatalf("screen continuation: %+v, %v", ev, err)
	}
}

func TestScreenFailsWhenOutputEndsBeforeSnapshot(t *testing.T) {
	m, p := start(t, 0)
	p.exit()
	if _, err := m.Screen(t.Context(), "p"); err != execenv.ErrUnavailable {
		t.Fatalf("screen after short output: %v", err)
	}
}

func TestRetryAdoptionWaitsForInterruptedReplay(t *testing.T) {
	m := New(nil)
	p := newPipeProc()
	t.Cleanup(p.exit)
	info := execenv.ProcessInfo{Tag: "pending", PID: p.PID(), Started: time.Now(), Running: true, Output: map[execenv.Stream]uint64{execenv.StreamPTY: 1}}
	adopt := Adopted{Spec: execenv.ProcessSpec{Tag: info.Tag, PTY: &execenv.Window{}}, Info: info}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := m.AdoptContext(ctx, adopt, p); err != context.DeadlineExceeded {
		t.Fatalf("first adoption: %v", err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if held, err := m.AwaitOutput(ctx, info); !held || err != context.DeadlineExceeded {
		t.Fatalf("unfinished replay: %v, %v", held, err)
	}
	if _, err := p.w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if held, err := m.AwaitOutput(t.Context(), info); !held || err != nil {
		t.Fatalf("replayed: %v, %v", held, err)
	}
	a, err := m.Attach(info.Tag, info.Output)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	info.PID++
	if _, err := m.AwaitOutput(t.Context(), info); err != execenv.ErrConflict {
		t.Fatalf("replacement process: %v", err)
	}
}
