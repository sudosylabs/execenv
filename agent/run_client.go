package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/sudosylabs/execenv"
	guestv1 "github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1"
	"github.com/sudosylabs/execenv/internal/procs"
	"github.com/sudosylabs/execenv/internal/wire"
)

// Start spawns spec in the guest and returns the host's handle on it. Its
// output streams from the guest at once; the host's history keeps it.
func (c *Client) Start(ctx context.Context, spec execenv.ProcessSpec) (procs.Backend, error) {
	if err := c.ioGuard(); err != nil {
		return nil, execenv.Error("start", err)
	}
	cctx, cancel := c.call(ctx)
	req := &guestv1.SpawnRequest{Spec: wire.ProcessSpecTo(spec), Attempt: rand.Text()}
	resp, err := c.agent.Spawn(cctx, connect.NewRequest(req))
	cancel()
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeCanceled, connect.CodeDeadlineExceeded, connect.CodeUnavailable, connect.CodeUnknown, connect.CodeInternal:
			// Resolve on the link even if the original operation timed out.
			// The guest either hands back the committed process or cancels it.
			resolveCtx, stop := c.call(context.Background())
			defer stop()
			resp, _ = c.agent.Spawn(resolveCtx, connect.NewRequest(&guestv1.SpawnRequest{Spec: req.Spec, Attempt: req.Attempt, Resolve: true}))
		}
		if resp == nil {
			return nil, c.failure("start", err)
		}
	}
	var started time.Time
	if t := resp.Msg.GetStarted(); t != nil {
		started = t.AsTime()
	}
	return c.open(ctx, spec.Tag, int(resp.Msg.GetPid()), spec.PTY != nil, started, nil, true)
}

// GuestProcess is a process the guest holds, as a restarted host finds it.
type GuestProcess struct {
	Spec execenv.ProcessSpec
	Info execenv.ProcessInfo
	// First is the oldest offset of each stream the guest still holds.
	First map[execenv.Stream]uint64
}

// Processes lists what the guest holds, running or exited.
func (c *Client) Processes(ctx context.Context) ([]GuestProcess, error) {
	ctx, cancel := c.call(ctx)
	defer cancel()
	resp, err := c.agent.ListProcesses(ctx, connect.NewRequest(&guestv1.ListProcessesRequest{}))
	if err != nil {
		return nil, c.failure("processes", err)
	}
	out := make([]GuestProcess, 0, len(resp.Msg.GetProcesses()))
	for _, gp := range resp.Msg.GetProcesses() {
		spec, ok := wire.ProcessSpecFrom(gp.GetSpec())
		if !ok {
			return nil, execenv.Error("processes", execenv.ErrUnavailable)
		}
		out = append(out, GuestProcess{Spec: spec, Info: wire.ProcessInfoFrom(gp.GetInfo()), First: wire.OffsetsFrom(gp.GetFirst())})
	}
	return out, nil
}

// Adopt reads on from a process the guest holds, from the oldest output it
// still has.
func (c *Client) Adopt(gp GuestProcess) (procs.Backend, error) {
	return c.AdoptContext(context.Background(), gp)
}

// AdoptContext bounds opening by ctx. The process outlives that context.
func (c *Client) AdoptContext(ctx context.Context, gp GuestProcess) (procs.Backend, error) {
	return c.open(ctx, gp.Spec.Tag, gp.Info.PID, gp.Spec.PTY != nil, gp.Info.Started, gp.First, false)
}

// open streams tag's output from the offsets negotiated with the guest.
func (c *Client) open(ctx context.Context, tag string, pid int, pty bool, started time.Time, from map[execenv.Stream]uint64, spawned bool) (procs.Backend, error) {
	b := &guestBackend{client: c, tag: tag, pid: pid, started: started, done: make(chan struct{}), writers: map[execenv.Stream]*io.PipeWriter{}, readers: map[execenv.Stream]io.Reader{}}
	names := []execenv.Stream{execenv.StreamStdout, execenv.StreamStderr}
	if pty {
		names = []execenv.Stream{execenv.StreamPTY}
	}
	for _, name := range names {
		r, w := io.Pipe()
		b.readers[name], b.writers[name] = r, w
	}
	stream, first, err := b.openOutput(ctx, from)
	if err != nil {
		if !spawned {
			return nil, err
		}
		// Spawn already committed. Keep ownership and the tag even if
		// opening was canceled. Reconcile from byte zero on the link.
		first = make(map[execenv.Stream]uint64, len(names))
		for _, name := range names {
			first[name] = 0
		}
	}
	b.first = first
	go b.receive(stream)
	return b, nil
}

// guestBackend is one guest process as the host's manager sees it.
type guestBackend struct {
	client  *Client
	tag     string
	pid     int
	first   map[execenv.Stream]uint64
	readers map[execenv.Stream]io.Reader
	writers map[execenv.Stream]*io.PipeWriter
	done    chan struct{}
	exit    execenv.ExitStatus
	started time.Time
	ended   time.Time
	err     error
}

var _ procs.Backend = (*guestBackend)(nil)

type outputStream struct {
	*connect.ServerStreamForClient[guestv1.OutputResponse]
	cancel context.CancelFunc
}

func (s *outputStream) close() {
	s.cancel()
	_ = s.Close()
}

// openOutput keeps cancellation connected through both headers and the
// opening acknowledgement. Once established, the link owns the stream.
func (b *guestBackend) openOutput(ctx context.Context, from map[execenv.Stream]uint64) (*outputStream, map[execenv.Stream]uint64, error) {
	c := b.client
	openCtx, finish := c.call(ctx)
	defer finish()
	streamCtx, cancel := context.WithCancel(c.ctx)
	stop := context.AfterFunc(openCtx, cancel)
	stream, err := c.agent.Output(streamCtx, connect.NewRequest(&guestv1.OutputRequest{Process: b.ref(), From: wire.OffsetsTo(from)}))
	var first map[execenv.Stream]uint64
	if err == nil {
		if !stream.Receive() {
			err = stream.Err()
		} else if stream.Msg().GetOpened() != nil {
			first = wire.OffsetsFrom(stream.Msg().GetFirst())
		}
	}
	stop()
	if openCtx.Err() != nil {
		err = openCtx.Err()
	} else if err != nil {
		err = c.failure("output", err)
	} else if len(first) != len(b.writers) {
		err = execenv.ErrUnavailable
	} else {
		for name := range b.writers {
			if at, ok := first[name]; !ok || at < from[name] {
				err = execenv.ErrUnavailable
				break
			}
		}
	}
	if err != nil {
		cancel()
		if stream != nil {
			_ = stream.Close()
		}
		return nil, nil, err
	}
	return &outputStream{stream, cancel}, first, nil
}

// Each new request acknowledges only bytes copied into the host pipes.
// A checkpoint is a normal continuation. Allow one interrupted RPC as
// well, including a cancelled first open after a successful spawn.
func (b *guestBackend) receive(stream *outputStream) {
	defer close(b.done)
	closePipes := func() {
		for _, w := range b.writers {
			_ = w.Close()
		}
	}
	defer closePipes()
	stop := context.AfterFunc(b.client.ctx, closePipes)
	defer stop()
	next := maps.Clone(b.first)
	retried := stream == nil
	for {
		if stream != nil {
			err := b.copyOutput(stream, next)
			if err == nil {
				return
			}
			if !errors.Is(err, errOutputCheckpoint) {
				if retried {
					b.err = err
					return
				}
				retried = true
			}
		}
		stream, b.err = b.resumeOutput(next)
		if b.err != nil {
			return
		}
	}
}

var errOutputCheckpoint = errors.New("output checkpoint")

func (b *guestBackend) resumeOutput(next map[execenv.Stream]uint64) (*outputStream, error) {
	ctx, cancel := b.client.call(b.client.ctx)
	defer cancel()
	for {
		reopened, first, err := b.openOutput(ctx, next)
		if errors.Is(err, execenv.ErrBusy) && ctx.Err() == nil {
			// The old handler can still be releasing the single reader.
			select {
			case <-time.After(25 * time.Millisecond):
				continue
			case <-ctx.Done():
			}
		}
		if err != nil {
			return nil, err
		}
		if !maps.Equal(next, first) {
			reopened.close()
			return nil, execenv.ErrUnavailable
		}
		return reopened, nil
	}
}

func (b *guestBackend) copyOutput(stream *outputStream, next map[execenv.Stream]uint64) error {
	defer stream.close()
	for stream.Receive() {
		msg := stream.Msg()
		if msg.GetCheckpoint() != nil {
			return errOutputCheckpoint
		}
		if exit := msg.GetExit(); exit != nil {
			b.exit = wire.ExitFrom(exit)
			if t := msg.GetEnded(); t != nil {
				b.ended = t.AsTime()
			}
			return nil
		}
		data := msg.GetData()
		name := execenv.Stream(data.GetStream())
		w, ok := b.writers[name]
		n := len(data.GetData())
		if !ok || n == 0 || n > wire.ChunkSize || data.GetOffset() != next[name] || next[name]+uint64(n) < next[name] {
			return execenv.ErrUnavailable
		}
		if _, err := w.Write(data.GetData()); err != nil {
			return execenv.ErrUnavailable
		}
		next[name] += uint64(n)
	}
	if err := stream.Err(); err != nil {
		return b.client.failure("output", err)
	}
	return execenv.ErrUnavailable
}

func (b *guestBackend) Streams() map[execenv.Stream]io.Reader { return b.readers }

func (b *guestBackend) OutputBase() map[execenv.Stream]uint64 { return b.first }

func (b *guestBackend) ref() *guestv1.ProcessRef {
	return &guestv1.ProcessRef{Tag: b.tag, Pid: int32(b.pid), Started: timestamppb.New(b.started)}
}

func (b *guestBackend) WriteInput(ctx context.Context, offset uint64, data []byte) (execenv.InputWrite, error) {
	ctx, cancel := b.client.call(ctx)
	defer cancel()
	ref := b.ref()
	receipt := execenv.InputWrite{From: offset, To: offset}
	for len(data) > 0 {
		n := min(len(data), wire.ChunkSize)
		resp, err := b.client.agent.Feed(ctx, connect.NewRequest(&guestv1.FeedRequest{Process: ref, Offset: offset, Data: data[:n]}))
		if err != nil {
			return receipt, b.client.failure("write_input", err)
		}
		from, next := resp.Msg.GetFrom(), resp.Msg.GetOffset()
		if from < offset || next < from || from < next && next-offset > uint64(n) {
			return receipt, execenv.ErrUnavailable
		}
		if receipt.From == receipt.To {
			receipt.From = from
		} else if from != receipt.To {
			return receipt, execenv.ErrUnavailable
		}
		receipt.To = next
		switch {
		case resp.Msg.GetTimedOut():
			return receipt, context.DeadlineExceeded
		case resp.Msg.GetClosed():
			return receipt, execenv.ErrClosed
		case next-offset < uint64(n):
			return receipt, execenv.ErrUnavailable
		}
		data = data[min(uint64(len(data)), next-offset):]
		offset = next
	}
	return receipt, nil
}

// CloseInput closes the process's input.
func (b *guestBackend) CloseInput() error {
	ctx, cancel := b.client.call(context.Background())
	defer cancel()
	_, err := b.client.agent.CloseFeed(ctx, connect.NewRequest(b.ref()))
	if errors.Is(b.client.failure("close_input", err), execenv.ErrClosed) {
		return nil
	}
	return b.client.failure("close_input", err)
}

func (b *guestBackend) Resize(ctx context.Context, w execenv.Window) error {
	ctx, cancel := b.client.call(ctx)
	defer cancel()
	_, err := b.client.agent.ResizeProcess(ctx, connect.NewRequest(&guestv1.ResizeRequest{Process: b.ref(), Window: wire.WindowTo(w)}))
	return b.client.failure("resize", err)
}

func (b *guestBackend) Screen(ctx context.Context) (execenv.Screen, error) {
	ctx, cancel := b.client.call(ctx)
	defer cancel()
	resp, err := b.client.agent.ProcessScreen(ctx, connect.NewRequest(&guestv1.ProcessScreenRequest{Process: b.ref()}))
	if err != nil {
		return execenv.Screen{}, b.client.failure("screen", err)
	}
	return wire.ScreenFrom(resp.Msg), nil
}

func (b *guestBackend) Signal(s execenv.Signal) error {
	ctx, cancel := b.client.call(context.Background())
	defer cancel()
	_, err := b.client.agent.SignalProcess(ctx, connect.NewRequest(&guestv1.SignalRequest{Process: b.ref(), Signal: string(s)}))
	// Only a response from the guest can confirm that the process exited.
	// A local link hangup also uses ErrClosed and must remain retryable.
	if errors.Is(wire.HostError("signal", err), execenv.ErrClosed) {
		return procs.ErrProcessExited
	}
	return b.client.failure("signal", err)
}

func (b *guestBackend) Wait() (execenv.ExitStatus, time.Time, error) {
	<-b.done
	return b.exit, b.ended, b.err
}

func (b *guestBackend) Started() time.Time { return b.started }

func (b *guestBackend) PID() int { return b.pid }
