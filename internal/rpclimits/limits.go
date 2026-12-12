// Package rpclimits shares one envelope table between the generated
// Connect clients and both services' handlers.
package rpclimits

import (
	"path"

	"connectrpc.com/connect"
	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/portconn"
)

// The transport caps both encoded and decompressed envelopes. Contract
// validation (path, metadata, chunk and resource limits) still applies.
const (
	maxReply       = 64 << 20
	ChunkSize      = 64 << 10
	MaxPortMessage = portconn.ChunkSize + 256
	maxFrame       = ChunkSize + 1024
	MaxInput       = 1 << 20
)

func Envelope(procedure string) (request, response int) {
	switch path.Base(procedure) {
	case "DialPort", "ConnectPort":
		return MaxPortMessage, MaxPortMessage
	case "InitializeProjection":
		return execenv.MaxProjectionInitializationBytes + 4096, maxReply
	case "ApplyProjection", "ConfirmObservationProjection":
		return execenv.MaxProjectionMetadataBytes + 4096, maxReply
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
		return 64 << 10, maxReply
	default:
		return 64 << 10, 4 << 20
	}
}

// NewClient is used by generated clients. Connect applies this bound
// both before and after decompression, including for streaming RPCs.
func NewClient[Req, Res any](client connect.HTTPClient, url string, options ...connect.ClientOption) *connect.Client[Req, Res] {
	_, maxRead := Envelope(url)
	return connect.NewClient[Req, Res](client, url, append(options, connect.WithReadMaxBytes(maxRead))...)
}
