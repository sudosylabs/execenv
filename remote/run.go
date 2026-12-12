package remote

import (
	"context"
	"errors"
	"io"
	"strconv"
	"sync"

	"connectrpc.com/connect"

	"github.com/sudosylabs/execenv"
	execenvv1 "github.com/sudosylabs/execenv/internal/gen/execenv/v1"
	"github.com/sudosylabs/execenv/internal/wire"
)

// FeatureProcess is a host that runs processes by tag.
const FeatureProcess = "process"

// FeatureScreen is a host that reads a terminal process's screen.
const FeatureScreen = "screen"

// Host side. Every call is stateless: a process lives on the host, not on
// the connection that started it, and an attachment is one stream.

func (h *server) StartProcess(ctx context.Context, req *connect.Request[execenvv1.StartProcessRequest]) (*connect.Response[execenvv1.ProcessInfo], error) {
	env, fence, err := h.fenced(req.Msg.GetFence())
	if err != nil {
		return nil, wire.Error(err)
	}
	spec, ok := wire.ProcessSpecFrom(req.Msg.GetSpec())
	if !ok {
		return nil, wire.Error(execenv.ErrInvalid)
	}
	info, err := env.Start(ctx, fence, spec)
	if err != nil {
		return nil, wire.Error(err)
	}
	return connect.NewResponse(wire.ProcessInfoTo(info)), nil
}

func (h *server) GetProcess(ctx context.Context, req *connect.Request[execenvv1.GetProcessRequest]) (*connect.Response[execenvv1.ProcessInfo], error) {
	env, err := h.env(execenv.ID(req.Msg.GetGrantId()), req.Msg.GetEpoch())
	if err != nil {
		return nil, wire.Error(err)
	}
	info, err := env.Process(ctx, req.Msg.GetTag())
	if err != nil {
		return nil, wire.Error(err)
	}
	return connect.NewResponse(wire.ProcessInfoTo(info)), nil
}

func (h *server) GetScreen(ctx context.Context, req *connect.Request[execenvv1.GetScreenRequest]) (*connect.Response[execenvv1.Screen], error) {
	env, err := h.env(execenv.ID(req.Msg.GetGrantId()), req.Msg.GetEpoch())
	if err != nil {
		return nil, wire.Error(err)
	}
	s, err := env.Screen(ctx, req.Msg.GetTag())
	if err != nil {
		return nil, wire.Error(err)
	}
	return connect.NewResponse(wire.ScreenTo(s)), nil
}

func (h *server) ListProcesses(ctx context.Context, req *connect.Request[execenvv1.ListProcessesRequest]) (*connect.Response[execenvv1.ListProcessesResponse], error) {
	env, err := h.env(execenv.ID(req.Msg.GetGrantId()), req.Msg.GetEpoch())
	if err != nil {
		return nil, wire.Error(err)
	}
	infos, err := env.ListProcesses(ctx)
	if err != nil {
		return nil, wire.Error(err)
	}
	out := &execenvv1.ListProcessesResponse{}
	for _, info := range infos {
		out.Processes = append(out.Processes, wire.ProcessInfoTo(info))
	}
	return connect.NewResponse(out), nil
}

// AttachProcess streams until the exit. Ending the stream, by the client or
// a lost connection, detaches; the process stays.
func (h *server) AttachProcess(ctx context.Context, req *connect.Request[execenvv1.AttachProcessRequest], stream *connect.ServerStream[execenvv1.OutputEvent]) error {
	env, err := h.env(execenv.ID(req.Msg.GetGrantId()), req.Msg.GetEpoch())
	if err != nil {
		return wire.Error(err)
	}
	att, err := env.AttachProcess(ctx, req.Msg.GetTag(), wire.OffsetsFrom(req.Msg.GetFrom()))
	if err != nil {
		return wire.Error(err)
	}
	defer att.Close()
	if err := stream.Send(&execenvv1.OutputEvent{Kind: execenvv1.OutputKind_OUTPUT_KIND_ATTACHED}); err != nil {
		return err
	}
	for {
		out, err := att.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return wire.Error(err)
		}
		if err := stream.Send(wire.OutputTo(out)); err != nil {
			return err
		}
	}
}

func (h *server) WriteInput(ctx context.Context, req *connect.Request[execenvv1.WriteInputRequest]) (*connect.Response[execenvv1.WriteInputResponse], error) {
	env, fence, err := h.fenced(req.Msg.GetFence())
	if err != nil {
		return nil, wire.Error(err)
	}
	if len(req.Msg.GetData()) > wire.MaxInput {
		return nil, wire.Error(execenv.ErrTooLarge)
	}
	written, err := env.WriteInput(ctx, fence, req.Msg.GetTag(), req.Msg.GetOffset(), req.Msg.GetData())
	if err != nil {
		// Keep any accepted bytes attributable even when the write failed.
		cerr := wire.Error(err).(*connect.Error)
		cerr.Meta().Set(inputFromHeader, strconv.FormatUint(written.From, 10))
		cerr.Meta().Set(inputOffsetHeader, strconv.FormatUint(written.To, 10))
		return nil, cerr
	}
	return connect.NewResponse(&execenvv1.WriteInputResponse{From: written.From, Offset: written.To}), nil
}

func (h *server) CloseInput(ctx context.Context, req *connect.Request[execenvv1.CloseInputRequest]) (*connect.Response[execenvv1.CloseInputResponse], error) {
	env, fence, err := h.fenced(req.Msg.GetFence())
	if err != nil {
		return nil, wire.Error(err)
	}
	if err := env.CloseInput(ctx, fence, req.Msg.GetTag()); err != nil {
		return nil, wire.Error(err)
	}
	return connect.NewResponse(&execenvv1.CloseInputResponse{}), nil
}

func (h *server) ResizeProcess(ctx context.Context, req *connect.Request[execenvv1.ResizeProcessRequest]) (*connect.Response[execenvv1.ResizeProcessResponse], error) {
	env, fence, err := h.fenced(req.Msg.GetFence())
	if err != nil {
		return nil, wire.Error(err)
	}
	window, ok := wire.WindowFrom(req.Msg.GetWindow())
	if !ok || execenv.ValidateWindow(window) != nil {
		return nil, wire.Error(execenv.ErrInvalid)
	}
	if err := env.Resize(ctx, fence, req.Msg.GetTag(), window); err != nil {
		return nil, wire.Error(err)
	}
	return connect.NewResponse(&execenvv1.ResizeProcessResponse{}), nil
}

func (h *server) SignalProcess(ctx context.Context, req *connect.Request[execenvv1.SignalProcessRequest]) (*connect.Response[execenvv1.SignalProcessResponse], error) {
	env, fence, err := h.fenced(req.Msg.GetFence())
	if err != nil {
		return nil, wire.Error(err)
	}
	if err := env.SignalProcess(ctx, fence, req.Msg.GetTag(), execenv.Signal(req.Msg.GetSignal())); err != nil {
		return nil, wire.Error(err)
	}
	return connect.NewResponse(&execenvv1.SignalProcessResponse{}), nil
}

// Client side.

func (e *remoteEnv) Start(ctx context.Context, fence execenv.ProjectionFence, spec execenv.ProcessSpec) (execenv.ProcessInfo, error) {
	if err := e.guard(fence); err != nil {
		return execenv.ProcessInfo{}, err
	}
	if err := execenv.ValidateProcessSpec(spec); err != nil {
		return execenv.ProcessInfo{}, err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	resp, err := e.client.procs.StartProcess(ctx, connect.NewRequest(&execenvv1.StartProcessRequest{Fence: wire.FenceTo(fence), Spec: wire.ProcessSpecTo(spec)}))
	if err != nil {
		return execenv.ProcessInfo{}, wire.HostError("start", err)
	}
	info := wire.ProcessInfoFrom(resp.Msg)
	if info.Tag != spec.Tag {
		return execenv.ProcessInfo{}, execenv.ErrUnavailable
	}
	return info, nil
}

func (e *remoteEnv) Process(ctx context.Context, tag string) (execenv.ProcessInfo, error) {
	if err := e.alive(); err != nil {
		return execenv.ProcessInfo{}, err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	resp, err := e.client.procs.GetProcess(ctx, connect.NewRequest(&execenvv1.GetProcessRequest{GrantId: string(e.id), Epoch: e.epoch, Tag: tag}))
	if err != nil {
		return execenv.ProcessInfo{}, wire.HostError("process", err)
	}
	return wire.ProcessInfoFrom(resp.Msg), nil
}

func (e *remoteEnv) Screen(ctx context.Context, tag string) (execenv.Screen, error) {
	if err := e.alive(); err != nil {
		return execenv.Screen{}, err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	resp, err := e.client.procs.GetScreen(ctx, connect.NewRequest(&execenvv1.GetScreenRequest{GrantId: string(e.id), Epoch: e.epoch, Tag: tag}))
	if err != nil {
		return execenv.Screen{}, wire.HostError("screen", err)
	}
	return wire.ScreenFrom(resp.Msg), nil
}

func (e *remoteEnv) ListProcesses(ctx context.Context) ([]execenv.ProcessInfo, error) {
	if err := e.alive(); err != nil {
		return nil, err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	resp, err := e.client.procs.ListProcesses(ctx, connect.NewRequest(&execenvv1.ListProcessesRequest{GrantId: string(e.id), Epoch: e.epoch}))
	if err != nil {
		return nil, wire.HostError("processes", err)
	}
	out := make([]execenv.ProcessInfo, 0, len(resp.Msg.GetProcesses()))
	for _, p := range resp.Msg.GetProcesses() {
		out = append(out, wire.ProcessInfoFrom(p))
	}
	return out, nil
}

// AttachProcess opens the output stream on the interactive connection. It
// outlives ctx; Close, the exit, or the client's Close end it.
func (e *remoteEnv) AttachProcess(ctx context.Context, tag string, from map[execenv.Stream]uint64) (execenv.Attachment, error) {
	if err := e.alive(); err != nil {
		return nil, err
	}
	// Bind both response headers and the initial acknowledgement to the
	// caller's deadline. A successful attachment then lives on the client.
	openCtx, finish := e.client.call(ctx)
	defer finish()
	sctx, cancel := context.WithCancel(e.client.ctx)
	stop := context.AfterFunc(openCtx, cancel)
	stream, err := e.client.procs.AttachProcess(sctx, connect.NewRequest(&execenvv1.AttachProcessRequest{GrantId: string(e.id), Epoch: e.epoch, Tag: tag, From: wire.OffsetsTo(from)}))
	if err == nil {
		if !stream.Receive() {
			err = stream.Err()
			if err == nil {
				err = execenv.ErrUnavailable
			}
		} else if stream.Msg().GetKind() != execenvv1.OutputKind_OUTPUT_KIND_ATTACHED {
			err = execenv.ErrUnavailable
		}
	}
	stop()
	if openCtx.Err() != nil {
		err = openCtx.Err()
	}
	if err != nil {
		cancel()
		if stream != nil {
			_ = stream.Close()
		}
		if errors.Is(err, execenv.ErrUnavailable) || openCtx.Err() != nil {
			return nil, err
		}
		return nil, wire.HostError("attach", err)
	}
	a := &remoteAttachment{env: e, stream: stream, ctx: sctx, cancel: cancel, events: make(chan attachEvent, 1)}
	e.mu.Lock()
	if e.atts == nil {
		e.atts = make(map[*remoteAttachment]struct{})
	}
	e.atts[a] = struct{}{}
	e.mu.Unlock()
	go a.pump()
	if e.revoked.Load() {
		a.end(execenv.ErrRevoked)
	}
	return a, nil
}

func (e *remoteEnv) endAttachments(err error) {
	e.mu.Lock()
	atts := make([]*remoteAttachment, 0, len(e.atts))
	for a := range e.atts {
		atts = append(atts, a)
	}
	e.mu.Unlock()
	for _, a := range atts {
		a.end(err)
	}
}

type attachEvent struct {
	out execenv.Output
	err error
}

// remoteAttachment pulls one event ahead of its reader, so HTTP/2 flow
// control holds the host back while the caller is slow.
type remoteAttachment struct {
	env    *remoteEnv
	stream *connect.ServerStreamForClient[execenvv1.OutputEvent]
	ctx    context.Context
	cancel context.CancelFunc
	events chan attachEvent

	mu   sync.Mutex
	dead error
	last error
}

func (a *remoteAttachment) pump() {
	defer close(a.events)
	defer a.stream.Close()
	for a.stream.Receive() {
		out, ok := wire.OutputFrom(a.stream.Msg())
		if !ok {
			a.deliver(attachEvent{err: execenv.ErrUnavailable})
			return
		}
		if !a.deliver(attachEvent{out: out}) {
			return
		}
	}
	err := a.stream.Err()
	switch {
	case err == nil:
		err = io.EOF
	case a.env.client.ctx.Err() != nil:
		err = execenv.Error("attach", execenv.ErrConnection)
	default:
		err = wire.HostError("attach", err)
	}
	a.deliver(attachEvent{err: err})
}

func (a *remoteAttachment) deliver(ev attachEvent) bool {
	select {
	case a.events <- ev:
		return true
	case <-a.ctx.Done():
		return false
	}
}

func (a *remoteAttachment) Next(ctx context.Context) (execenv.Output, error) {
	a.mu.Lock()
	if a.dead != nil {
		err := a.dead
		a.mu.Unlock()
		return execenv.Output{}, err
	}
	if a.last != nil {
		err := a.last
		a.mu.Unlock()
		return execenv.Output{}, err
	}
	a.mu.Unlock()
	var ev attachEvent
	select {
	case got, ok := <-a.events:
		if !ok {
			if a.ctx.Err() != nil {
				return execenv.Output{}, a.deadOr(execenv.ErrConnection)
			}
			return execenv.Output{}, a.deadOr(execenv.ErrClosed)
		}
		ev = got
	case <-ctx.Done():
		return execenv.Output{}, ctx.Err()
	case <-a.ctx.Done():
		return execenv.Output{}, a.deadOr(execenv.ErrConnection)
	}
	if ev.err != nil {
		a.mu.Lock()
		a.last = ev.err
		a.mu.Unlock()
		a.env.forget(a)
		return execenv.Output{}, a.deadOr(ev.err)
	}
	if err := a.deadOr(nil); err != nil {
		return execenv.Output{}, err
	}
	return ev.out, nil
}

func (a *remoteAttachment) deadOr(err error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dead != nil {
		return a.dead
	}
	return err
}

func (a *remoteAttachment) end(err error) {
	a.mu.Lock()
	if a.dead == nil {
		a.dead = err
	}
	a.mu.Unlock()
	a.cancel()
	a.env.forget(a)
}

// Close detaches. The process keeps running on the host.
func (a *remoteAttachment) Close() error {
	a.end(execenv.ErrClosed)
	return nil
}

func (e *remoteEnv) forget(a *remoteAttachment) {
	e.mu.Lock()
	delete(e.atts, a)
	e.mu.Unlock()
}

// These headers carry the accepted range when WriteInput fails.
const (
	inputFromHeader   = "Execenv-Input-From"
	inputOffsetHeader = "Execenv-Input-Offset"
)

func (e *remoteEnv) WriteInput(ctx context.Context, fence execenv.ProjectionFence, tag string, offset uint64, data []byte) (execenv.InputWrite, error) {
	if err := e.guard(fence); err != nil {
		return execenv.InputWrite{}, err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	var total execenv.InputWrite
	for {
		n := min(len(data), wire.MaxInput)
		r, err := e.writePart(ctx, fence, tag, offset, data[:n])
		if total.From == total.To {
			total = r
		} else if total.To == r.From {
			total.To = r.To
		} else if err == nil {
			return total, execenv.ErrConflict
		}
		if err != nil || n == len(data) {
			return total, err
		}
		if r.To < offset || r.To-offset < uint64(n) {
			return total, execenv.ErrUnavailable
		}
		data = data[min(uint64(len(data)), r.To-offset):]
		offset = r.To
		if len(data) == 0 {
			return total, nil
		}
	}
}
func (e *remoteEnv) writePart(ctx context.Context, fence execenv.ProjectionFence, tag string, offset uint64, data []byte) (execenv.InputWrite, error) {
	resp, err := e.client.procs.WriteInput(ctx, connect.NewRequest(&execenvv1.WriteInputRequest{Fence: wire.FenceTo(fence), Tag: tag, Offset: offset, Data: data}))
	if err != nil {
		var cerr *connect.Error
		var written execenv.InputWrite
		if errors.As(err, &cerr) {
			written.From, _ = strconv.ParseUint(cerr.Meta().Get(inputFromHeader), 10, 64)
			written.To, _ = strconv.ParseUint(cerr.Meta().Get(inputOffsetHeader), 10, 64)
		}
		return written, wire.HostError("write_input", err)
	}
	return execenv.InputWrite{From: resp.Msg.GetFrom(), To: resp.Msg.GetOffset()}, nil
}

func (e *remoteEnv) CloseInput(ctx context.Context, fence execenv.ProjectionFence, tag string) error {
	if err := e.guard(fence); err != nil {
		return err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	_, err := e.client.procs.CloseInput(ctx, connect.NewRequest(&execenvv1.CloseInputRequest{Fence: wire.FenceTo(fence), Tag: tag}))
	return wire.HostError("close_input", err)
}

func (e *remoteEnv) Resize(ctx context.Context, fence execenv.ProjectionFence, tag string, w execenv.Window) error {
	if err := e.guard(fence); err != nil {
		return err
	}
	if err := execenv.ValidateWindow(w); err != nil {
		return err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	_, err := e.client.procs.ResizeProcess(ctx, connect.NewRequest(&execenvv1.ResizeProcessRequest{Fence: wire.FenceTo(fence), Tag: tag, Window: wire.WindowTo(w)}))
	return wire.HostError("resize", err)
}

func (e *remoteEnv) SignalProcess(ctx context.Context, fence execenv.ProjectionFence, tag string, s execenv.Signal) error {
	if err := e.guard(fence); err != nil {
		return err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	_, err := e.client.procs.SignalProcess(ctx, connect.NewRequest(&execenvv1.SignalProcessRequest{Fence: wire.FenceTo(fence), Tag: tag, Signal: string(s)}))
	return wire.HostError("signal", err)
}
