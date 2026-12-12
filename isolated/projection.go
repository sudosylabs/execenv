package isolated

import (
	"context"
	"io"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/agent"
	"github.com/sudosylabs/execenv/internal/observations"
)

func (e *environment) projectionClient() (*agent.Client, error) {
	return e.live("projection")
}
func (e *environment) UploadProjectionContent(ctx context.Context, fence execenv.ProjectionFence, reader io.Reader) (execenv.ContentReference, error) {
	if reader == nil {
		return execenv.ContentReference{}, execenv.ErrInvalid
	}
	if execenv.ValidateProjectionFence(fence) != nil {
		return execenv.ContentReference{}, execenv.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return execenv.ContentReference{}, err
	}
	// Check the fence, then stream outside the control serializer: a large
	// body must not hold up a freeze. The guest binds the fence again when it
	// registers the body, so a fence that moves meanwhile is still refused.
	var client *agent.Client
	err := e.control.Run(ctx, fence, func() error {
		var err error
		client, err = e.projectionClient()
		return err
	})
	if err != nil {
		return execenv.ContentReference{}, err
	}
	return client.UploadProjectionContent(ctx, fence, reader)
}
func (e *environment) InitializeProjection(ctx context.Context, request execenv.ProjectionInitialization) (execenv.ProjectionReceipt, error) {
	var receipt execenv.ProjectionReceipt
	err := e.control.Run(ctx, request.Fence, func() error {
		client, err := e.projectionClient()
		if err != nil {
			return err
		}
		receipt, err = client.InitializeProjection(ctx, request)
		return err
	})
	return receipt, err
}
func (e *environment) ApplyProjection(ctx context.Context, request execenv.ProjectionApply) (execenv.ProjectionReceipt, error) {
	var receipt execenv.ProjectionReceipt
	err := e.control.Run(ctx, request.Fence, func() error {
		client, err := e.projectionClient()
		if err != nil {
			return err
		}
		receipt, err = client.ApplyProjection(ctx, request)
		return err
	})
	return receipt, err
}

// Observe looks at the guest once per pass of a wait, each under the
// control serializer, so a freeze or revoke never waits for the wait.
func (e *environment) Observe(ctx context.Context, request execenv.ObserveRequest) (execenv.ObservationPage, error) {
	if err := execenv.ValidateObserveRequest(request); err != nil {
		return execenv.ObservationPage{}, err
	}
	return observations.Wait(ctx, request.Wait, nil, func() (execenv.ObservationPage, error) {
		var page execenv.ObservationPage
		err := e.control.Run(ctx, request.Fence, func() error {
			client, err := e.projectionClient()
			if err != nil {
				return err
			}
			started := time.Now()
			page, err = client.Observe(ctx, request.Fence, request.After, request.Limit)
			e.host.metrics.Observation(&e.stats, started, page, err)
			return err
		})
		return page, err
	})
}
func (e *environment) AcknowledgeObservations(ctx context.Context, fence execenv.ProjectionFence, through uint64) error {
	return e.control.Run(ctx, fence, func() error {
		client, err := e.projectionClient()
		if err != nil {
			return err
		}
		return e.stats.Acknowledge(through, client.AcknowledgeObservations(ctx, fence, through))
	})
}
func (e *environment) OpenObservationContent(ctx context.Context, fence execenv.ProjectionFence, reference execenv.ContentReference) (io.ReadCloser, error) {
	var reader io.ReadCloser
	err := e.control.Run(ctx, fence, func() error {
		client, err := e.projectionClient()
		if err != nil {
			return err
		}
		reader, err = client.OpenObservationContent(ctx, fence, reference)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &fencedReader{env: e, ctx: ctx, fence: fence, inner: reader}, nil
}

type fencedReader struct {
	env   *environment
	ctx   context.Context
	fence execenv.ProjectionFence
	inner io.ReadCloser
}

func (r *fencedReader) Read(p []byte) (int, error) {
	var n int
	err := r.env.control.Run(r.ctx, r.fence, func() error { var err error; n, err = r.inner.Read(p); return err })
	return n, err
}
func (r *fencedReader) Close() error { return r.inner.Close() }

func (e *environment) ConfirmObservationProjection(ctx context.Context, binding execenv.ObservationProjection) error {
	return e.control.Run(ctx, binding.Fence, func() error {
		client, err := e.projectionClient()
		if err != nil {
			return err
		}
		return client.ConfirmObservationProjection(ctx, binding)
	})
}
