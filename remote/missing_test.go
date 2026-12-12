package remote

import (
	"errors"
	"testing"

	"connectrpc.com/connect"

	"github.com/sudosylabs/execenv"
	execenvv1 "github.com/sudosylabs/execenv/internal/gen/execenv/v1"
	"github.com/sudosylabs/execenv/internal/wire"
)

func TestMissingSpecReturnsInvalid(t *testing.T) {
	_, err := new(server).EnsureGrant(t.Context(), connect.NewRequest(&execenvv1.EnsureGrantRequest{}))
	if !errors.Is(wire.HostError("ensure", err), execenv.ErrInvalid) {
		t.Fatalf("missing spec: %v", err)
	}
}
