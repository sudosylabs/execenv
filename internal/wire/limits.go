package wire

import (
	"connectrpc.com/connect"
	"github.com/sudosylabs/execenv/internal/rpclimits"
)

const (
	ChunkSize      = rpclimits.ChunkSize
	MaxInput       = rpclimits.MaxInput
	MaxPortMessage = rpclimits.MaxPortMessage
)

// Limits is shared by public and guest handlers, including newly added RPCs.
func Limits() connect.HandlerOption {
	return connect.WithConditionalHandlerOptions(func(spec connect.Spec) []connect.HandlerOption {
		in, out := rpclimits.Envelope(spec.Procedure)
		return []connect.HandlerOption{connect.WithReadMaxBytes(in), connect.WithSendMaxBytes(out)}
	})
}
