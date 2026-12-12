package remote

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	execenvv1 "github.com/sudosylabs/execenv/internal/gen/execenv/v1"
	"github.com/sudosylabs/execenv/internal/gen/execenv/v1/execenvv1connect"
)

type stalledAttach struct {
	execenvv1connect.ProcessServiceClient
	started chan struct{}
}

func (s stalledAttach) AttachProcess(ctx context.Context, _ *connect.Request[execenvv1.AttachProcessRequest]) (*connect.ServerStreamForClient[execenvv1.OutputEvent], error) {
	close(s.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAttachCancellationBeforeHeaders(t *testing.T) {
	clientCtx, closeClient := context.WithCancel(t.Context())
	defer closeClient()
	s := stalledAttach{started: make(chan struct{})}
	e := &remoteEnv{client: &Client{ctx: clientCtx, procs: s}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := e.AttachProcess(ctx, "tag", nil)
		result <- err
	}()
	<-s.started
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("AttachProcess returned %v, want canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("AttachProcess still waiting for headers")
	}
}
