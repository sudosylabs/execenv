package agent

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/sudosylabs/execenv"
	guestv1 "github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1"
	"github.com/sudosylabs/execenv/internal/wire"
)

// ReleaseProcess forgets only the completed process the host names.
func (c *Client) ReleaseProcess(ctx context.Context, info execenv.ProcessInfo) error {
	if err := execenv.ValidateProcessIdentity(info); err != nil {
		return err
	}
	ctx, cancel := c.call(ctx)
	defer cancel()
	_, err := c.agent.ReleaseProcess(ctx, connect.NewRequest(&guestv1.ProcessRef{
		Tag: info.Tag, Pid: int32(info.PID), Started: timestamppb.New(info.Started),
	}))
	return c.failure("release_process", err)
}

func (s *server) ReleaseProcess(_ context.Context, req *connect.Request[guestv1.ProcessRef]) (*connect.Response[guestv1.Empty], error) {
	ref := req.Msg
	info := execenv.ProcessInfo{Tag: ref.GetTag(), PID: int(ref.GetPid()), Started: ref.GetStarted().AsTime()}
	if ref.GetStarted().CheckValid() != nil || execenv.ValidateProcessIdentity(info) != nil {
		return nil, wire.Error(execenv.ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guard(); err != nil {
		return nil, wire.Error(err)
	}
	if p := s.procs[info.Tag]; p != nil {
		if info.PID != p.cmd.Process.Pid || !info.Started.Equal(p.started) {
			return nil, wire.Error(execenv.ErrConflict)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.exited || p.pumping != 0 {
			return nil, wire.Error(execenv.ErrBusy)
		}
		delete(s.procs, info.Tag)
	}
	return connect.NewResponse(&guestv1.Empty{}), nil
}
