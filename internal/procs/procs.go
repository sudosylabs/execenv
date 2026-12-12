// Package procs runs a grant's processes above whatever starts them.
//
// It keeps each process's output history per stream, by absolute offset, so
// any number of readers can attach and resume where they left off; it takes
// input by offset, so a resend duplicates nothing; it ends a process left
// unattached past its grace, or running past its timeout; and it freezes
// and ends with the grant. The adapter supplies only how a process starts.
package procs

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/ring"
)

// Backend is one running process, as the adapter started it.
type Backend interface {
	// Streams are the process's outputs: StreamPTY, or StreamStdout and
	// StreamStderr. Each ends with io.EOF once the process closes it.
	Streams() map[execenv.Stream]io.Reader
	// OutputBase is the first offset negotiated when opening each stream.
	// Nil means no negotiation was needed.
	OutputBase() map[execenv.Stream]uint64
	// WriteInput reports newly accepted input, or an empty range at the known position.
	WriteInput(ctx context.Context, offset uint64, data []byte) (execenv.InputWrite, error)
	CloseInput() error
	Resize(ctx context.Context, w execenv.Window) error
	Signal(s execenv.Signal) error
	// Screen is the terminal's screen; only a terminal process is asked.
	Screen(ctx context.Context) (execenv.Screen, error)
	// Wait blocks until the process has exited and reports the exit time
	// when the backend recorded it.
	Wait() (execenv.ExitStatus, time.Time, error)
	// Started reports the backend start time when known.
	Started() time.Time
	PID() int
}

// Starter starts a process for spec.
type Starter func(ctx context.Context, spec execenv.ProcessSpec) (Backend, error)

// killDelay is how long a timed-out process has between TERM and KILL.
const killDelay = 5 * time.Second

// ErrProcessExited reports that a backend confirmed the process exited.
var ErrProcessExited = errors.New("process exited")

// Manager is one grant's processes.
type Manager struct {
	start Starter
	now   func() time.Time

	mu          sync.Mutex
	procs       map[string]*proc
	retired     map[*proc]struct{}
	frozen      bool
	ended       error
	thawDone    chan struct{}
	thawUntil   time.Time
	pendingThaw int
	thawEpoch   uint64
}

// New returns a manager that starts processes with start.
func New(start Starter) *Manager {
	return NewWithClock(start, time.Now)
}

// NewWithClock uses now for process deadline calculations.
func NewWithClock(start Starter, now func() time.Time) *Manager {
	return &Manager{start: start, now: now, procs: make(map[string]*proc), retired: make(map[*proc]struct{})}
}

type proc struct {
	m       *Manager
	spec    execenv.ProcessSpec
	charge  Budget
	backend Backend
	started time.Time
	ended   time.Time
	rings   map[execenv.Stream]*ring.Ring
	cond    *sync.Cond

	input       uint64
	inputMu     sync.Mutex
	exited      bool
	exit        execenv.ExitStatus
	streamErr   error
	streamDone  bool
	releasing   bool
	streaming   int
	attached    int
	deadlines   Deadlines
	timer       *time.Timer
	blocked     bool // the backend refused a deadline signal until reopen
	retryAt     [deadlineCount]time.Time
	inFlight    bool
	flightKind  deadlineKind
	thawPending [deadlineCount]bool
}

func (m *Manager) guard() error {
	if m.ended != nil {
		return m.ended
	}
	if m.frozen || (m.pendingThaw != 0 && m.now().Before(m.thawUntil)) {
		return execenv.ErrFrozen
	}
	return nil
}

// Start starts spec. A tag still running is ErrConflict; one that exited
// is replaced.
func (m *Manager) Start(ctx context.Context, spec execenv.ProcessSpec) (execenv.ProcessInfo, error) {
	if err := execenv.ValidateProcessSpec(spec); err != nil {
		return execenv.ProcessInfo{}, err
	}
	if spec.HistoryBytes == 0 {
		spec.HistoryBytes = execenv.DefaultHistoryBytes
	}
	m.mu.Lock()
	if err := m.guard(); err != nil {
		m.mu.Unlock()
		return execenv.ProcessInfo{}, err
	}
	old := m.procs[spec.Tag]
	if old != nil && old.releasing {
		m.mu.Unlock()
		return execenv.ProcessInfo{}, execenv.ErrBusy
	}
	if old != nil && !old.exited {
		m.mu.Unlock()
		return execenv.ProcessInfo{}, execenv.ErrConflict
	}
	charge, err := m.reserveLocked(spec, old, true)
	if err != nil {
		m.mu.Unlock()
		return execenv.ProcessInfo{}, err
	}
	// Hold the tag while the backend starts.
	placeholder := &proc{m: m, spec: spec, charge: charge}
	placeholder.cond = sync.NewCond(&m.mu)
	m.procs[spec.Tag] = placeholder
	m.mu.Unlock()

	backend, err := m.start(ctx, spec)
	m.mu.Lock()
	if err != nil {
		if old == nil {
			delete(m.procs, spec.Tag)
		} else {
			m.procs[spec.Tag] = old
		}
		m.mu.Unlock()
		return execenv.ProcessInfo{}, err
	}
	if old != nil {
		m.retired[old] = struct{}{}
		old.retireLocked()
		placeholder.charge = Reservation(spec)
	}
	if spec.PTY == nil && !spec.Stdin {
		_ = backend.CloseInput()
	}
	placeholder.runLocked(backend, m.now(), nil, nil)
	placeholder.scheduleDeadlineLocked()
	info, ended := placeholder.infoLocked(), m.ended
	m.mu.Unlock()
	if ended != nil {
		_ = backend.Signal(execenv.SignalKill)
	}
	return info, nil
}

// Adopted is a process a restarted host finds still held by the guest.
type Adopted struct {
	Spec execenv.ProcessSpec
	Info execenv.ProcessInfo
	// From is where each stream's output resumes.
	From map[execenv.Stream]uint64
	// Deadlines, when available, are the previous manager's deadlines.
	Deadlines *Deadlines
}

// adoptCatchUp bounds how long Adopt waits for the output a process had
// already produced to arrive.
const adoptCatchUp = 5 * time.Second

// Adopt takes over a process the adapter found running, or exited, after
// a restart. Its history starts at From; readers asking for older output
// are told it was truncated.
func (m *Manager) Adopt(a Adopted, backend Backend) error {
	return m.AdoptContext(context.Background(), a, backend)
}

// AdoptContext bounds replay by the adoption context and the catch-up timeout.
func (m *Manager) AdoptContext(ctx context.Context, a Adopted, backend Backend) error {
	spec := a.Spec
	if err := execenv.ValidateProcessSpec(spec); err != nil {
		return err
	}
	if spec.HistoryBytes == 0 {
		spec.HistoryBytes = execenv.DefaultHistoryBytes
	}
	m.mu.Lock()
	// A frozen grant adopts too: its processes were already running.
	if m.ended != nil {
		err := m.ended
		m.mu.Unlock()
		return err
	}
	if _, ok := m.procs[spec.Tag]; ok {
		m.mu.Unlock()
		return execenv.ErrConflict
	}
	charge, err := m.reserveLocked(spec, nil, a.Info.Running)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	p := &proc{m: m, spec: spec, charge: charge, input: a.Info.Input, exited: !a.Info.Running, exit: a.Info.Exit, ended: a.Info.Ended}
	if p.exited && p.ended.IsZero() {
		// Older backends may have no retained exit timestamp.
		p.ended = m.now()
	}
	p.cond = sync.NewCond(&m.mu)
	m.procs[spec.Tag] = p
	p.runLocked(backend, a.Info.Started, a.From, a.Deadlines)
	m.mu.Unlock()
	p.deliverDeadlines()
	m.mu.Lock()
	defer m.mu.Unlock()
	// Readers resume at offsets they had before the restart, so Adopt
	// returns once the history reaches where the process stood.
	return p.awaitReplayLocked(ctx, a.Info.Output)
}

// AwaitOutput resumes a previous adoption interrupted while replaying.
// A known tag still owns its stream. Reopening it would race the first
// reader, and skipping replay would expose a partially restored history.
func (m *Manager) AwaitOutput(ctx context.Context, info execenv.ProcessInfo) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ended != nil {
		return false, m.ended
	}
	p := m.procs[info.Tag]
	if p == nil {
		return false, nil
	}
	if p.backend == nil || p.backend.PID() != info.PID || !p.started.Equal(info.Started) {
		return true, execenv.ErrConflict
	}
	return true, p.awaitReplayLocked(ctx, info.Output)
}

func (p *proc) awaitReplayLocked(ctx context.Context, until map[execenv.Stream]uint64) error {
	ctx, cancel := context.WithTimeout(ctx, adoptCatchUp)
	defer cancel()
	return p.awaitLocked(ctx, until)
}

// awaitLocked waits until a snapshot taken at the source is readable in
// the local rings. An interrupted stream cannot satisfy an offset promise.
func (p *proc) awaitLocked(ctx context.Context, until map[execenv.Stream]uint64) error {
	m := p.m
	stop := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		p.cond.Broadcast()
		m.mu.Unlock()
	})
	defer stop()
	for {
		if m.ended != nil {
			return m.ended
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.procs[p.spec.Tag] != p {
			return execenv.ErrConflict
		}
		if p.streamErr != nil {
			return p.streamErr
		}
		if p.caughtUp(until) {
			return nil
		}
		if p.streaming == 0 {
			return execenv.ErrUnavailable
		}
		p.cond.Wait()
	}
}

func (p *proc) caughtUp(until map[execenv.Stream]uint64) bool {
	for name, offset := range until {
		if r := p.rings[name]; r == nil || r.Total() < offset {
			return false
		}
	}
	return true
}

// runLocked starts reading backend's output from the offsets in from and
// arms the process's timeout and grace.
func (p *proc) runLocked(backend Backend, started time.Time, from map[execenv.Stream]uint64, deadlines *Deadlines) {
	p.backend = backend
	p.spec.Argv, p.spec.Env, p.spec.Dir = nil, nil, ""
	p.started = started
	if actual := backend.Started(); !actual.IsZero() {
		p.started = actual
	}
	p.rings = make(map[execenv.Stream]*ring.Ring)
	if base := backend.OutputBase(); base != nil {
		// The backing ring may have rolled since the list operation.
		from = base
	}
	streams := backend.Streams()
	for name := range streams {
		p.rings[name] = ring.New(int(p.spec.HistoryBytes), from[name])
	}
	p.streaming = len(streams)
	for name, r := range streams {
		go p.pump(name, r)
	}
	go p.wait()
	if deadlines != nil {
		p.deadlines = *deadlines
		if !p.m.frozen {
			p.deadlines = p.deadlines.resume(p.m.now())
		}
	} else {
		if p.m.frozen {
			p.deadlines.pause(p.m.now())
		}
		if p.spec.Timeout > 0 {
			p.deadlines.at[timeoutDeadline] = started.Add(p.spec.Timeout)
		}
		p.armGraceLocked()
	}
}

func (p *proc) pump(name execenv.Stream, r io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			p.m.mu.Lock()
			p.rings[name].Write(buf[:n])
			p.cond.Broadcast()
			p.m.mu.Unlock()
		}
		if err != nil {
			p.m.mu.Lock()
			p.streaming--
			p.retireLocked()
			p.cond.Broadcast()
			p.m.mu.Unlock()
			return
		}
	}
}

func (p *proc) wait() {
	status, ended, err := p.backend.Wait()
	if ended.IsZero() {
		ended = p.m.now()
	}
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	p.streamDone = true
	p.retireLocked()
	if err != nil {
		p.streamErr = err
		p.cond.Broadcast()
		return
	}
	if !p.exited {
		p.exited, p.exit, p.ended = true, status, ended
	}
	p.clearPendingLocked()
	p.stopDeadlineLocked()
	p.cond.Broadcast()
}

func (p *proc) infoLocked() execenv.ProcessInfo {
	out := execenv.ProcessInfo{Tag: p.spec.Tag, PTY: p.spec.PTY != nil, Started: p.started, Ended: p.ended, Running: !p.exited, Exit: p.exit, Input: p.input, Output: make(map[execenv.Stream]uint64)}
	if p.backend != nil {
		out.PID = p.backend.PID()
	}
	for name, r := range p.rings {
		out.Output[name] = r.Total()
	}
	return out
}

func (m *Manager) get(tag string) (*proc, error) {
	p, ok := m.procs[tag]
	if !ok || p.backend == nil {
		return nil, execenv.ErrNotFound
	}
	return p, nil
}

// Process describes tag.
func (m *Manager) Process(tag string) (execenv.ProcessInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ended != nil {
		return execenv.ProcessInfo{}, m.ended
	}
	p, err := m.get(tag)
	if err != nil {
		return execenv.ProcessInfo{}, err
	}
	return p.infoLocked(), p.streamErr
}

// List describes every process, running or exited.
func (m *Manager) List() ([]execenv.ProcessInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ended != nil {
		return nil, m.ended
	}
	out := make([]execenv.ProcessInfo, 0, len(m.procs))
	for _, p := range m.procs {
		if p.backend != nil {
			out = append(out, p.infoLocked())
		}
	}
	return out, nil
}

// WriteInput appends data at offset and reports the range taken.
func (m *Manager) WriteInput(ctx context.Context, tag string, offset uint64, data []byte) (execenv.InputWrite, error) {
	m.mu.Lock()
	if err := m.guard(); err != nil {
		m.mu.Unlock()
		return execenv.InputWrite{}, err
	}
	p, err := m.get(tag)
	if err != nil {
		m.mu.Unlock()
		return execenv.InputWrite{}, err
	}
	if p.spec.PTY == nil && !p.spec.Stdin {
		m.mu.Unlock()
		return execenv.InputWrite{}, execenv.ErrInvalid
	}
	m.mu.Unlock()
	p.inputMu.Lock()
	defer p.inputMu.Unlock()
	m.mu.Lock()
	if err := m.guard(); err != nil {
		m.mu.Unlock()
		return execenv.InputWrite{}, err
	}
	current, exited := p.input, p.exited
	m.mu.Unlock()
	written := execenv.InputWrite{From: current, To: current}
	if offset > current {
		return written, execenv.ErrConflict
	}
	skip := current - offset
	if skip >= uint64(len(data)) {
		return written, nil
	}
	if exited {
		return written, execenv.ErrClosed
	}
	rest := data[skip:]
	receipt, err := p.backend.WriteInput(ctx, current, rest)
	if receipt.From < current || receipt.To < receipt.From ||
		receipt.From < receipt.To && receipt.To-current > uint64(len(rest)) {
		return written, execenv.ErrUnavailable
	}
	m.mu.Lock()
	p.input = receipt.To
	m.mu.Unlock()
	return receipt, err
}

func (m *Manager) live(tag string) (*proc, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.guard(); err != nil {
		return nil, err
	}
	p, err := m.get(tag)
	if err != nil {
		return nil, err
	}
	if p.exited {
		return nil, execenv.ErrClosed
	}
	return p, nil
}

func (m *Manager) CloseInput(tag string) error {
	p, err := m.live(tag)
	if err != nil {
		return err
	}
	return p.backend.CloseInput()
}

func (m *Manager) Resize(ctx context.Context, tag string, w execenv.Window) error {
	p, err := m.live(tag)
	if err != nil {
		return err
	}
	if p.spec.PTY == nil || execenv.ValidateWindow(w) != nil {
		return execenv.ErrInvalid
	}
	return p.backend.Resize(ctx, w)
}

// Screen is a terminal process's screen, running or exited.
func (m *Manager) Screen(ctx context.Context, tag string) (execenv.Screen, error) {
	m.mu.Lock()
	if m.ended != nil {
		err := m.ended
		m.mu.Unlock()
		return execenv.Screen{}, err
	}
	p, err := m.get(tag)
	m.mu.Unlock()
	if err != nil {
		return execenv.Screen{}, err
	}
	if p.spec.PTY == nil {
		return execenv.Screen{}, execenv.ErrInvalid
	}
	screen, err := p.backend.Screen(ctx)
	if err != nil {
		return execenv.Screen{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := p.awaitLocked(ctx, map[execenv.Stream]uint64{execenv.StreamPTY: screen.Offset}); err != nil {
		return execenv.Screen{}, err
	}
	return screen, nil
}

func (m *Manager) Signal(tag string, s execenv.Signal) error {
	switch s {
	case execenv.SignalInterrupt, execenv.SignalTerminate, execenv.SignalKill, execenv.SignalHangup, execenv.SignalQuit:
	default:
		return execenv.ErrInvalid
	}
	p, err := m.live(tag)
	if err != nil {
		return err
	}
	err = p.backend.Signal(s)
	if errors.Is(err, ErrProcessExited) {
		return nil
	}
	return err
}

// Freeze refuses input and starts until Thaw. Output already produced
// stays readable.
func (m *Manager) Freeze() {
	m.mu.Lock()
	m.frozen = true
	now := m.now()
	for _, p := range m.procs {
		p.deadlines.pause(now)
		p.stopDeadlineLocked()
	}
	m.mu.Unlock()
}

func (m *Manager) Thaw() {
	gateDeadline := time.Now().Add(thawGrace)
	m.mu.Lock()
	m.frozen = false
	m.thawEpoch++
	m.closeThawGateLocked()
	now := m.now()
	m.thawUntil = now.Add(thawGrace)
	m.thawDone = make(chan struct{})
	done := m.thawDone
	m.pendingThaw = 0
	for _, p := range m.procs {
		p.blocked = false
		clear(p.retryAt[:])
		clear(p.thawPending[:])
		p.deadlines = p.deadlines.resume(now)
		p.markPendingLocked(now)
		p.scheduleDeadlineLocked()
	}
	if m.pendingThaw == 0 {
		m.closeThawGateLocked()
	}
	m.mu.Unlock()

	timer := time.NewTimer(time.Until(gateDeadline))
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		m.mu.Lock()
		if m.thawDone == done {
			m.closeThawGateLocked()
		}
		m.mu.Unlock()
	}
}

// End kills every process and fails every call and attachment with cause.
func (m *Manager) End(cause error) {
	m.end(cause, true)
}

// Disconnect ends the host side when the owner is disposing of the backend.
func (m *Manager) Disconnect(cause error) {
	m.end(cause, false)
}

func (m *Manager) end(cause error, signal bool) {
	m.mu.Lock()
	if m.ended != nil {
		m.mu.Unlock()
		return
	}
	m.ended = cause
	for p := range m.retired {
		p.cond.Broadcast()
	}
	var backends []Backend
	for _, p := range m.procs {
		p.stopDeadlineLocked()
		p.clearPendingLocked()
		if signal && p.backend != nil && !p.exited {
			backends = append(backends, p.backend)
		}
		p.cond.Broadcast()
	}
	m.mu.Unlock()
	for _, b := range backends {
		_ = b.Signal(execenv.SignalKill)
	}
}

// Live reports whether any process is running.
func (m *Manager) Live() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.procs {
		if p.backend != nil && !p.exited {
			return true
		}
	}
	return false
}

// Attach reads tag's output from the offsets in from.
func (m *Manager) Attach(tag string, from map[execenv.Stream]uint64) (execenv.Attachment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ended != nil {
		return nil, m.ended
	}
	p, err := m.get(tag)
	if err != nil {
		return nil, err
	}
	if p.releasing {
		return nil, execenv.ErrBusy
	}
	a := &attachment{m: m, p: p, offsets: make(map[execenv.Stream]uint64), names: make([]execenv.Stream, 0, len(p.rings))}
	for name, r := range p.rings {
		at, ok := from[name]
		if !ok {
			at = r.First()
		}
		if at > r.Total() {
			return nil, execenv.ErrInvalid
		}
		a.offsets[name] = at
		a.names = append(a.names, name)
	}
	for name := range from {
		if _, ok := p.rings[name]; !ok {
			return nil, execenv.ErrInvalid
		}
	}
	// Once a detach signal has been claimed it may already be in
	// transit. Allow reattachment when that attempt has resolved.
	if !p.exited && p.inFlight && p.flightKind.detach() {
		return nil, execenv.ErrBusy
	}
	p.attached++
	p.clearGraceLocked()
	p.scheduleDeadlineLocked()
	return a, nil
}

type attachment struct {
	m       *Manager
	p       *proc
	offsets map[execenv.Stream]uint64
	names   []execenv.Stream
	next    int
	closed  bool
	done    bool
}

func (a *attachment) Next(ctx context.Context) (execenv.Output, error) {
	m := a.m
	m.mu.Lock()
	defer m.mu.Unlock()
	p := a.p
	stop := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		if p != nil {
			p.cond.Broadcast()
		}
		m.mu.Unlock()
	})
	defer stop()
	for {
		if a.closed {
			return execenv.Output{}, execenv.ErrClosed
		}
		if m.ended != nil {
			return execenv.Output{}, m.ended
		}
		if err := ctx.Err(); err != nil {
			return execenv.Output{}, err
		}
		if a.done {
			return execenv.Output{}, io.EOF
		}
		for range a.names {
			name := a.names[a.next%len(a.names)]
			a.next++
			r := a.p.rings[name]
			at := a.offsets[name]
			if first := r.First(); at < first {
				a.offsets[name] = first
				return execenv.Output{Kind: execenv.OutputTruncated, Stream: name, Offset: at, To: first}, nil
			}
			if at < r.Total() {
				data := r.Read(at, 32<<10)
				a.offsets[name] = at + uint64(len(data))
				return execenv.Output{Kind: execenv.OutputData, Stream: name, Offset: at, Data: data}, nil
			}
		}
		if a.p.streamErr != nil && a.p.streaming == 0 {
			return execenv.Output{}, a.p.streamErr
		}
		if a.p.streamDone && a.p.exited && a.p.streaming == 0 {
			a.done = true
			return execenv.Output{Kind: execenv.OutputExit, Exit: a.p.exit}, nil
		}
		a.p.cond.Wait()
	}
}

func (a *attachment) Close() error {
	m := a.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	p := a.p
	a.p = nil
	p.attached--
	p.retireLocked()
	p.armGraceLocked()
	p.scheduleDeadlineLocked()
	p.cond.Broadcast()
	return nil
}
