package agent

import (
	"context"

	"connectrpc.com/connect"

	"github.com/sudosylabs/execenv"
	guestv1 "github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1"
	execenvv1 "github.com/sudosylabs/execenv/internal/gen/execenv/v1"
	"github.com/sudosylabs/execenv/internal/wire"
)

// Advance orders a running revision against final publication, even while
// the workload is still quiesced during a thaw.
func (c *Client) Advance(ctx context.Context, fence execenv.ProjectionFence) error {
	ctx, cancel := c.call(ctx)
	defer cancel()
	_, err := c.agent.Advance(ctx, connect.NewRequest(wire.FenceTo(fence)))
	return c.failure("advance", err)
}

func (s *server) Advance(ctx context.Context, req *connect.Request[execenvv1.Fence]) (*connect.Response[guestv1.Empty], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.journal == nil {
		return nil, wire.Error(execenv.ErrUnavailable)
	}
	if err := s.journal.Bind(wire.FenceFrom(req.Msg)); err != nil {
		return nil, wire.Error(err)
	}
	return connect.NewResponse(&guestv1.Empty{}), nil
}
