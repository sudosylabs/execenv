package wire

import (
	"path"

	"connectrpc.com/connect"
	"github.com/sudosylabs/execenv"
)

// The transport caps both encoded and decompressed envelopes. Contract
// validation (path, metadata, chunk and resource limits) still applies.
const (
	MaxReply = 64 << 20
	maxFrame = ChunkSize + 1024
	MaxInput = 1 << 20
)

func envelope(procedure string) (request, response int) {
	switch path.Base(procedure) {
	case "DialPort", "ConnectPort":
		return MaxPortMessage, MaxPortMessage
	case "InitializeProjection":
		return execenv.MaxProjectionInitializationBytes + 4096, MaxReply
	case "ApplyProjection", "ConfirmObservationProjection":
		return execenv.MaxProjectionMetadataBytes + 4096, MaxReply
	case "PutSeed", "WriteFile", "Import", "UploadContent", "Feed":
		return maxFrame, maxFrame
	case "WriteInput":
		return MaxInput + 4096, maxFrame
	case "StartProcess", "Spawn":
		return 2 * execenv.MaxProcessSpecBytes, 1 << 20
	case "Export":
		return 4 << 20, maxFrame
	case "ReadFile", "ReadObservationContent", "Output", "AttachProcess":
		return 64 << 10, 1 << 20
	case "List", "ListGrants", "Observe", "ListProcesses", "ListSeeds", "GetReport", "Hello", "ObserveProcesses":
		return 64 << 10, MaxReply
	default:
		return 64 << 10, 4 << 20
	}
}

// Limits is shared by public and guest handlers, including newly added RPCs.
func Limits() connect.HandlerOption {
	return connect.WithConditionalHandlerOptions(func(spec connect.Spec) []connect.HandlerOption {
		in, out := envelope(spec.Procedure)
		return []connect.HandlerOption{connect.WithReadMaxBytes(in), connect.WithSendMaxBytes(out)}
	})
}
