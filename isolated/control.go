package isolated

import (
	"context"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/control"
)

func (e *environment) Epoch() string { return e.control.Epoch() }
func (e *environment) ControlStatus(ctx context.Context) (execenv.ControlReceipt, error) {
	return e.control.Status(ctx)
}
func (e *environment) Control(ctx context.Context, request execenv.ControlRequest) (execenv.ControlReceipt, error) {
	change := control.Transition{Prepare: func() error {
		switch request.State {
		case execenv.ControlFrozen:
			return e.freeze(ctx)
		case execenv.ControlRunning:
			return e.thaw(ctx, request.Fence)
		case execenv.ControlRevoked:
			e.host.hub.Terminal(request.Fence)
			return e.stop(execenv.ErrRevoked)
		default:
			return execenv.ErrInvalid
		}
	}}
	if request.State == execenv.ControlRunning {
		change.Publish = e.publishRunning
		change.Compensate = e.containUnconfirmed
	}
	receipt, err := e.control.ExecuteTransition(ctx, request, change)
	if err == nil && request.State == execenv.ControlRevoked {
		return receipt, e.host.revokeExact(ctx, e)
	}
	return receipt, err
}
