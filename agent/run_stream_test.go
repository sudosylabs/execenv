package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/sudosylabs/execenv"
	guestv1 "github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1"
	"github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1/guestv1connect"
	"github.com/sudosylabs/execenv/internal/procs"
	"github.com/sudosylabs/execenv/internal/wire"
)

type interruptedOutput struct {
	guestv1connect.UnimplementedAgentServiceHandler
	stalled chan struct{}
	gap     bool
	attempt atomic.Int32
}

func (s *interruptedOutput) Output(ctx context.Context, req *connect.Request[guestv1.OutputRequest], stream *connect.ServerStream[guestv1.OutputResponse]) error {
	if s.stalled != nil {
		close(s.stalled)
		<-ctx.Done()
		return ctx.Err()
	}
	at := req.Msg.GetFrom()["pty"]
	n := s.attempt.Add(1)
	if ref := req.Msg.GetProcess(); ref.GetTag() != "job" || ref.GetPid() != 10 || !ref.GetStarted().AsTime().Equal(time.Unix(1, 0)) || at != uint64(n-1) {
		return wire.Error(execenv.ErrConflict)
	}
	if err := stream.Send(&guestv1.OutputResponse{First: map[string]uint64{"pty": at}, Event: &guestv1.OutputResponse_Opened{Opened: &guestv1.Empty{}}}); err != nil {
		return err
	}
	if n == 2 && s.gap {
		at++
	}
	if err := stream.Send(&guestv1.OutputResponse{Event: &guestv1.OutputResponse_Data{Data: &guestv1.Chunk{Stream: "pty", Offset: at, Data: []byte{byte('a' + n - 1)}}}}); err != nil {
		return err
	}
	if n == 1 {
		return wire.Error(execenv.ErrUnavailable)
	}
	return stream.Send(&guestv1.OutputResponse{Event: &guestv1.OutputResponse_Exit{Exit: wire.ExitTo(execenv.ExitStatus{Code: 3})}})
}

func outputClient(t *testing.T, handler *interruptedOutput) (*Client, GuestProcess) {
	host, guest := net.Pipe()
	go new(server).serveLink(t.Context(), guest, handler)
	c := NewClient(host)
	t.Cleanup(func() { _ = c.Close() })
	gp := GuestProcess{Spec: execenv.ProcessSpec{Tag: "job", PTY: &execenv.Window{}}, Info: execenv.ProcessInfo{Tag: "job", PID: 10, Running: true, Started: time.Unix(1, 0)}}
	return c, gp
}

func TestAdoptCancellationBeforeOpeningEvent(t *testing.T) {
	handler := &interruptedOutput{stalled: make(chan struct{})}
	c, gp := outputClient(t, handler)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := c.AdoptContext(ctx, gp); result <- err }()
	select {
	case <-handler.stalled:
	case <-time.After(5 * time.Second):
		t.Fatal("guest did not receive request")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled adoption returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("adoption still waiting for the opening event")
	}
}

func TestInterruptedOutputReopensAtDeliveredOffset(t *testing.T) {
	for _, gap := range []bool{false, true} {
		handler := &interruptedOutput{gap: gap}
		c, gp := outputClient(t, handler)
		ctx, cancel := context.WithCancel(t.Context())
		b, err := c.AdoptContext(ctx, gp)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		m := procs.New(c.Start)
		err = m.Adopt(procs.Adopted{Spec: gp.Spec, Info: gp.Info}, b)
		if err != nil {
			t.Fatal(err)
		}
		a, err := m.Attach("job", nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
		var data []byte
		for {
			out, err := a.Next(ctx)
			if err != nil {
				if !gap || !errors.Is(err, execenv.ErrUnavailable) || string(data) != "a" {
					t.Fatalf("interrupted output len=%d, %v", len(data), err)
				}
				if _, err := m.Process("job"); !errors.Is(err, execenv.ErrUnavailable) {
					t.Fatalf("status of interrupted stream: %v", err)
				}
				break
			}
			if out.Kind == execenv.OutputExit {
				if gap || out.Exit.Code != 3 || out.Exit.Signal != 0 || string(data) != "ab" {
					t.Fatalf("unexpected exit %+v after %d bytes", out.Exit, len(data))
				}
				if _, err := a.Next(ctx); err != io.EOF {
					t.Fatalf("after exit: %v", err)
				}
				break
			}
			data = append(data, out.Data...)
		}
		cancel()
		_ = a.Close()
		select {
		case <-c.Done():
			t.Fatal("an interrupted output RPC closed the guest link")
		default:
		}
	}
}

// Lose one response in transit after the guest has written it. Keep
// the link, the actual Output handler and the producer running.
type interruptResponse struct {
	connect.UnaryInterceptorFunc
	cancel context.CancelFunc
	once   atomic.Bool
}

func (i *interruptResponse) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		if spec.Procedure != guestv1connect.AgentServiceOutputProcedure || i.once.Swap(true) {
			return conn
		}
		return &cutStream{StreamingClientConn: conn, cancel: i.cancel}
	}
}

type cutStream struct {
	connect.StreamingClientConn
	cancel    context.CancelFunc
	delivered int
}

func (s *cutStream) Receive(msg any) error {
	// Normally deliver the opening event and the first chunk. For a
	// cancelled spawn, interrupt before even the opening event arrives.
	if s.cancel == nil && s.delivered < 2 {
		s.delivered++
		return s.StreamingClientConn.Receive(msg)
	}
	for s.StreamingClientConn.Receive(new(guestv1.OutputResponse)) == nil {
	}
	if s.cancel != nil {
		s.cancel()
	}
	return connect.NewError(connect.CodeUnavailable, io.ErrUnexpectedEOF)
}

func TestGuestRetainsInFlightOutputUntilDelivered(t *testing.T) {
	for _, mode := range []string{"interrupted", "cancelled-spawn"} {
		t.Run(mode, func(t *testing.T) {
			s := &server{home: t.TempDir(), procs: make(map[string]*guestProc)}
			s.processes.Store(true)
			defer s.stopAll()
			body := bytes.Repeat([]byte("output 0123456789\n"), guestHistory/8)
			if err := os.WriteFile(filepath.Join(s.home, "body"), body, 0600); err != nil {
				t.Fatal(err)
			}
			host, guest := net.Pipe()
			go s.serveLink(t.Context(), guest, s)
			c := NewClient(host)
			defer c.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fault := &interruptResponse{UnaryInterceptorFunc: func(next connect.UnaryFunc) connect.UnaryFunc { return next }}
			if mode == "cancelled-spawn" {
				fault.cancel = cancel
			}
			c.agent = guestv1connect.NewAgentServiceClient(&http.Client{Transport: c.transport}, linkBase, connect.WithInterceptors(fault))
			b, err := c.Start(ctx, execenv.ProcessSpec{Tag: "writer", Argv: []string{"cat", "body"}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(b.Streams()[execenv.StreamStdout])
			if err != nil {
				t.Fatal(err)
			}
			status, _, err := b.Wait()
			if !fault.once.Load() || mode == "cancelled-spawn" && ctx.Err() == nil {
				t.Fatal("stream interruption not exercised")
			}
			if err != nil || status.Code != 0 || !bytes.Equal(got, body) {
				t.Fatalf("received %d of %d, exit %v: %v", len(got), len(body), status, err)
			}
		})
	}
}
