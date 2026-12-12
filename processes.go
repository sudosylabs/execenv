package execenv

import (
	"context"
	"strings"
	"time"
)

// Stream is one output of a process: its terminal, or its stdout and
// stderr.
type Stream string

const (
	StreamPTY    Stream = "pty"
	StreamStdout Stream = "stdout"
	StreamStderr Stream = "stderr"
)

// Signal is what a caller may send a process.
type Signal string

const (
	SignalInterrupt Signal = "INT"
	SignalTerminate Signal = "TERM"
	SignalKill      Signal = "KILL"
	SignalHangup    Signal = "HUP"
	SignalQuit      Signal = "QUIT"
)

// Process limits.
const (
	// MaxProcesses is how many started processes a grant runs at once.
	MaxProcesses = 32
	// MaxRetainedProcesses counts both live and exited incarnations. An
	// old incarnation with readers still attached counts after tag reuse.
	MaxRetainedProcesses = 64
	// MaxRetainedHistoryBytes is the per-grant output reservation. Each
	// stream reserves at least RecoveryHistoryBytes for reconnect.
	MaxRetainedHistoryBytes = 256 << 20
	RecoveryHistoryBytes    = 2 << 20
	// Each PTY reserves MaxWindowCells so an accepted resize always fits
	// the grant's screen budget, including after process exit.
	MaxWindowAxis          = 512
	MaxWindowCells         = 32 << 10
	MaxRetainedScreenCells = 1 << 20
	// MaxProcessSpecBytes limits argv, environment and working directory.
	MaxProcessSpecBytes  = 128 << 10
	MaxRetainedSpecBytes = 2 << 20
	// MaxPortConns is how many port connections a grant can hold at once.
	MaxPortConns = 64
	// DefaultHistoryBytes and MaxHistoryBytes bound the output kept per
	// stream for resume.
	DefaultHistoryBytes = 1 << 20
	MaxHistoryBytes     = 4 << 20
	// MaxTagBytes bounds a process tag; tags use the id alphabet.
	MaxTagBytes = 64
)

// ProcessSpec starts one process in a grant. A shell is a process with a
// terminal; a command is one without.
type ProcessSpec struct {
	// Tag names the process. It is the caller's, unique among the grant's
	// running processes; every other call addresses the process by it.
	Tag string
	// Argv is the program and its arguments. Empty with a terminal is the
	// image's login shell.
	Argv []string
	// Env adds to the workload's environment; Dir is the working directory,
	// relative to the workspace ("" is the workspace).
	Env map[string]string
	Dir string
	// PTY, when set, gives the process a terminal of that size: one output
	// stream, and input to the terminal.
	PTY *Window
	// Stdin keeps a command's standard input open for WriteInput. Without
	// it a command's input is closed at once.
	Stdin bool
	// HistoryBytes is output kept per stream for resume: DefaultHistoryBytes
	// when zero, at most MaxHistoryBytes.
	HistoryBytes int64
	// DetachGrace, when set, ends the process once nothing has been
	// attached to it for that long. Zero never ends it for that reason.
	DetachGrace time.Duration
	// Timeout, when set, ends the process that long after it started: it is
	// sent TERM, then KILL five seconds later.
	Timeout time.Duration
}

// ExitStatus is how a process ended: an exit code, or the signal that
// killed it.
type ExitStatus struct {
	Code   int
	Signal int
}

// ProcessInfo describes one process.
type ProcessInfo struct {
	Tag     string
	PID     int
	PTY     bool
	Started time.Time
	// Ended is the host wall-clock time of exit, or zero while running.
	// Adoption may use its own time when the original exit time is unavailable.
	Ended time.Time
	// Running is false once the process has exited; Exit says how.
	Running bool
	Exit    ExitStatus
	// Output is the end offset of each stream: how many bytes it has
	// produced. Input is how many bytes of input the process has taken.
	Output map[Stream]uint64
	Input  uint64
}

// InputWrite is the absolute range [From, To) a process took from one
// WriteInput call. From equals To when the process took no bytes.
type InputWrite struct {
	From uint64
	To   uint64
}

// OutputKind is what one Output event carries.
type OutputKind uint8

const (
	// OutputData is bytes of one stream, at Offset.
	OutputData OutputKind = iota + 1
	// OutputTruncated says bytes from Offset to To were dropped from the
	// stream's history before this reader got them.
	OutputTruncated
	// OutputExit is the process's exit; it is always the last event.
	OutputExit
)

// Output is one event of an attachment.
type Output struct {
	Kind   OutputKind
	Stream Stream
	Offset uint64
	To     uint64
	Data   []byte
	Exit   ExitStatus
}

// Attachment reads one process's output from chosen offsets. Any number may
// be attached to a process at once; attaching keeps it from its
// DetachGrace.
type Attachment interface {
	// Next blocks for the next event. After OutputExit it returns io.EOF;
	// once the grant has ended it returns why (ErrRevoked, ErrLost).
	Next(ctx context.Context) (Output, error)
	// Close detaches.
	Close() error
}

// Screen is a terminal process's screen as its terminal shows it, as of an
// output offset. Data redraws it on a blank terminal of Window's size:
// its text and styles, the cursor, and whether the program is on the
// alternate screen. Attaching from Offset then continues it exactly.
type Screen struct {
	Data   []byte
	Offset uint64
	Window Window
	// AltScreen is set while a full-screen program has the alternate
	// screen. The main screen behind it is not in Data.
	AltScreen bool
	// CursorRow and CursorCol are 0-based; CursorHidden is set when the
	// program hid it.
	CursorRow, CursorCol int
	CursorHidden         bool
	// Text is each row as plain text, trailing blanks trimmed.
	Text []string
}

// Processes runs processes in a grant. Starting and every input or signal
// carry the grant's fence; reading does not.
type Processes interface {
	Start(ctx context.Context, fence ProjectionFence, spec ProcessSpec) (ProcessInfo, error)
	Process(ctx context.Context, tag string) (ProcessInfo, error)
	ListProcesses(ctx context.Context) ([]ProcessInfo, error)
	// AttachProcess reads tag's output from the given offsets; a stream not
	// named starts at the oldest byte still held. If a detach signal is
	// already in flight, AttachProcess returns ErrBusy until it resolves.
	AttachProcess(ctx context.Context, tag string, from map[Stream]uint64) (Attachment, error)
	// WriteInput appends data at offset. Bytes the process already took are
	// dropped, so a caller resending after a lost connection duplicates
	// nothing. An offset beyond what it took is ErrConflict.
	// InputWrite.To reports where input stands when known, even on error.
	// If From < To, the process took data[From-offset : To-offset].
	WriteInput(ctx context.Context, fence ProjectionFence, tag string, offset uint64, data []byte) (InputWrite, error)
	CloseInput(ctx context.Context, fence ProjectionFence, tag string) error
	Resize(ctx context.Context, fence ProjectionFence, tag string, window Window) error
	SignalProcess(ctx context.Context, fence ProjectionFence, tag string, signal Signal) error
	// Screen is a terminal process's screen now. A process without a
	// terminal is ErrInvalid. It keeps working after the process exits.
	Screen(ctx context.Context, tag string) (Screen, error)
}

// ValidateWindow applies the same default dimensions as the terminal.
func ValidateWindow(w Window) error {
	if w.Cols == 0 {
		w.Cols = 80
	}
	if w.Rows == 0 {
		w.Rows = 24
	}
	if w.Cols > MaxWindowAxis || w.Rows > MaxWindowAxis || int(w.Cols)*int(w.Rows) > MaxWindowCells {
		return ErrInvalid
	}
	return nil
}

// ProcessSpecBytes counts the retained variable-sized command metadata,
// including separators in the argument vector and environment.
func ProcessSpecBytes(spec ProcessSpec) int {
	n := len(spec.Dir)
	for _, arg := range spec.Argv {
		n += len(arg) + 1
	}
	for key, value := range spec.Env {
		n += len(key) + len(value) + 2
	}
	return n
}

// ValidateProcessSpec refuses a spec that can never start.
func ValidateProcessSpec(spec ProcessSpec) error {
	if len(spec.Tag) > MaxTagBytes || validateName(spec.Tag) != nil {
		return ErrInvalid
	}
	if len(spec.Argv) == 0 && spec.PTY == nil {
		return ErrInvalid
	}
	if len(spec.Argv) > MaxProcessArgs*4 || len(spec.Env) > MaxProcessArgs*4 || ProcessSpecBytes(spec) > MaxProcessSpecBytes {
		return ErrInvalid
	}
	if spec.Dir != "" && ValidatePath(spec.Dir) != nil {
		return ErrInvalid
	}
	if spec.PTY != nil && ValidateWindow(*spec.PTY) != nil {
		return ErrInvalid
	}
	for _, arg := range spec.Argv {
		if strings.IndexByte(arg, 0) >= 0 {
			return ErrInvalid
		}
	}
	for k, v := range spec.Env {
		if k == "" || len(k) > 256 || strings.ContainsAny(k, "=\x00") || strings.IndexByte(v, 0) >= 0 {
			return ErrInvalid
		}
	}
	if spec.HistoryBytes < 0 || spec.HistoryBytes > MaxHistoryBytes || spec.DetachGrace < 0 || spec.Timeout < 0 {
		return ErrInvalid
	}
	return nil
}

// ProcessReleaser frees a completed process's retained history and screen.
// The identity is Tag, PID and Started as returned by Start or Process.
// A missing tag is already released. A different incarnation returns
// ErrConflict. Running, draining or still attached processes return ErrBusy.
// A remote host without release support returns ErrFeature.
type ProcessReleaser interface {
	ReleaseProcess(ctx context.Context, fence ProjectionFence, process ProcessInfo) error
}

// ValidateProcessIdentity checks the fields that identify a retained process.
func ValidateProcessIdentity(info ProcessInfo) error {
	if len(info.Tag) > MaxTagBytes || validateName(info.Tag) != nil || !validPID(info.PID) || info.Started.IsZero() {
		return ErrInvalid
	}
	return nil
}
