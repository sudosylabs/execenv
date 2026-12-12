package remote

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/sudosylabs/execenv"
	execenvv1 "github.com/sudosylabs/execenv/internal/gen/execenv/v1"
	"github.com/sudosylabs/execenv/internal/wire"
)

func (e *remoteEnv) ReleaseProcess(ctx context.Context, fence execenv.ProjectionFence, info execenv.ProcessInfo) error {
	if err := e.guard(fence); err != nil {
		return err
	}
	if !e.client.processRelease {
		return execenv.ErrFeature
	}
	if err := execenv.ValidateProcessIdentity(info); err != nil {
		return err
	}
	ctx, cancel := e.client.call(ctx)
	defer cancel()
	_, err := e.client.procs.ReleaseProcess(ctx, connect.NewRequest(&execenvv1.ReleaseProcessRequest{
		Fence: wire.FenceTo(fence), Tag: info.Tag, Pid: int32(info.PID), Started: timestamppb.New(info.Started),
	}))
	return wire.HostError("release_process", err)
}

func (h *server) ReleaseProcess(ctx context.Context, req *connect.Request[execenvv1.ReleaseProcessRequest]) (*connect.Response[execenvv1.ReleaseProcessResponse], error) {
	env, fence, err := h.fenced(req.Msg.GetFence())
	if err != nil {
		return nil, wire.Error(err)
	}
	releaser, ok := env.(execenv.ProcessReleaser)
	if !ok {
		return nil, wire.Error(execenv.ErrFeature)
	}
	info := execenv.ProcessInfo{Tag: req.Msg.GetTag(), PID: int(req.Msg.GetPid()), Started: req.Msg.GetStarted().AsTime()}
	if req.Msg.GetStarted().CheckValid() != nil || execenv.ValidateProcessIdentity(info) != nil {
		return nil, wire.Error(execenv.ErrInvalid)
	}
	if err := releaser.ReleaseProcess(ctx, fence, info); err != nil {
		return nil, wire.Error(err)
	}
	return connect.NewResponse(&execenvv1.ReleaseProcessResponse{}), nil
}
