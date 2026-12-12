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

// Use fully qualified names so a new service cannot accidentally inherit
// another service's budget just by reusing a method name.
const (
	agent      = "/execenv.guest.v1.AgentService/"
	host       = "/execenv.v1.HostService/"
	control    = "/execenv.v1.ControlService/"
	files      = "/execenv.v1.FileService/"
	journal    = "/execenv.v1.JournalService/"
	port       = "/execenv.v1.PortService/"
	process    = "/execenv.v1.ProcessService/"
	logService = "/execenv.v1.ProcessLogService/"
)

type limits struct{ request, response int }

var envelopes = map[string]limits{
	agent + "Hello":                        {64 << 10, maxReply},
	agent + "Spawn":                        {2 * execenv.MaxProcessSpecBytes, 1 << 20},
	agent + "ListProcesses":                {64 << 10, maxReply},
	agent + "Output":                       {64 << 10, 1 << 20},
	agent + "Feed":                         {maxFrame, maxFrame},
	agent + "CloseFeed":                    {64 << 10, 4 << 20},
	agent + "ResizeProcess":                {64 << 10, 4 << 20},
	agent + "SignalProcess":                {64 << 10, 4 << 20},
	agent + "ReleaseProcess":               {64 << 10, 4 << 20},
	agent + "ProcessScreen":                {64 << 10, 4 << 20},
	agent + "DialPort":                     {MaxPortMessage, MaxPortMessage},
	agent + "ListeningPorts":               {64 << 10, 4 << 20},
	agent + "Advance":                      {64 << 10, 4 << 20},
	agent + "Freeze":                       {64 << 10, 4 << 20},
	agent + "Thaw":                         {64 << 10, 4 << 20},
	agent + "ObserveProcesses":             {64 << 10, maxReply},
	agent + "AcknowledgeProcesses":         {64 << 10, 4 << 20},
	agent + "UploadContent":                {maxFrame, maxFrame},
	agent + "InitializeProjection":         {execenv.MaxProjectionInitializationBytes + 4096, maxReply},
	agent + "ApplyProjection":              {execenv.MaxProjectionMetadataBytes + 4096, maxReply},
	agent + "Observe":                      {64 << 10, maxReply},
	agent + "ReadObservationContent":       {64 << 10, 1 << 20},
	agent + "ConfirmObservationProjection": {execenv.MaxProjectionMetadataBytes + 4096, maxReply},
	agent + "AcknowledgeObservations":      {64 << 10, 4 << 20},
	agent + "Stat":                         {64 << 10, 4 << 20},
	agent + "List":                         {64 << 10, maxReply},
	agent + "ReadFile":                     {64 << 10, 1 << 20},
	agent + "WriteFile":                    {maxFrame, maxFrame},
	agent + "GetTransfer":                  {64 << 10, 4 << 20},
	agent + "MakeDirectory":                {64 << 10, 4 << 20},
	agent + "Move":                         {64 << 10, 4 << 20},
	agent + "Remove":                       {64 << 10, 4 << 20},
	agent + "Import":                       {maxFrame, maxFrame},
	agent + "Export":                       {4 << 20, maxFrame},

	host + "Hello":       {64 << 10, maxReply},
	host + "GetReport":   {64 << 10, maxReply},
	host + "EnsureGrant": {64 << 10, 4 << 20},
	host + "RevokeGrant": {64 << 10, 4 << 20},
	host + "PutSeed":     {maxFrame, maxFrame},
	host + "ListSeeds":   {64 << 10, maxReply},
	host + "DeleteSeed":  {64 << 10, 4 << 20},
	host + "ListGrants":  {64 << 10, maxReply},
	host + "WaitGrant":   {64 << 10, 4 << 20},
	host + "WatchGrant":  {64 << 10, 4 << 20},
	host + "WatchHost":   {64 << 10, 4 << 20},

	control + "Control":       {64 << 10, 4 << 20},
	control + "ControlStatus": {64 << 10, 4 << 20},
	control + "UpdateLimits":  {64 << 10, 4 << 20},

	files + "Stat":          {64 << 10, 4 << 20},
	files + "List":          {64 << 10, maxReply},
	files + "ReadFile":      {64 << 10, 1 << 20},
	files + "WriteFile":     {maxFrame, maxFrame},
	files + "GetTransfer":   {64 << 10, 4 << 20},
	files + "MakeDirectory": {64 << 10, 4 << 20},
	files + "Move":          {64 << 10, 4 << 20},
	files + "Remove":        {64 << 10, 4 << 20},
	files + "Import":        {maxFrame, maxFrame},
	files + "Export":        {4 << 20, maxFrame},

	journal + "UploadContent":                {maxFrame, maxFrame},
	journal + "InitializeProjection":         {execenv.MaxProjectionInitializationBytes + 4096, maxReply},
	journal + "ApplyProjection":              {execenv.MaxProjectionMetadataBytes + 4096, maxReply},
	journal + "Observe":                      {64 << 10, maxReply},
	journal + "ReadObservationContent":       {64 << 10, 1 << 20},
	journal + "ConfirmObservationProjection": {execenv.MaxProjectionMetadataBytes + 4096, maxReply},
	journal + "AcknowledgeObservations":      {64 << 10, 4 << 20},

	port + "ConnectPort": {MaxPortMessage, MaxPortMessage},
	port + "ListPorts":   {64 << 10, 4 << 20},

	process + "StartProcess":   {2 * execenv.MaxProcessSpecBytes, 1 << 20},
	process + "GetProcess":     {64 << 10, 4 << 20},
	process + "ListProcesses":  {64 << 10, maxReply},
	process + "AttachProcess":  {64 << 10, 1 << 20},
	process + "WriteInput":     {MaxInput + 4096, maxFrame},
	process + "CloseInput":     {64 << 10, 4 << 20},
	process + "ResizeProcess":  {64 << 10, 4 << 20},
	process + "SignalProcess":  {64 << 10, 4 << 20},
	process + "ReleaseProcess": {64 << 10, 4 << 20},
	process + "GetScreen":      {64 << 10, 4 << 20},

	logService + "ObserveProcesses":     {64 << 10, maxReply},
	logService + "AcknowledgeProcesses": {64 << 10, 4 << 20},
}

// Defined lets code generation reject an incomplete table before serving.
func Defined(procedure string) bool {
	_, ok := envelopes[procedure]
	return ok
}

// Envelope requires the full Connect procedure path. Missing limits are
// a programming error, including for a new RPC with an existing method name.
func Envelope(procedure string) (request, response int) {
	limit, ok := envelopes[procedure]
	if !ok {
		panic("missing RPC envelope for " + procedure)
	}
	return limit.request, limit.response
}

// NewClient is used by generated clients. Connect applies this bound
// both before and after decompression, including for streaming RPCs.
func NewClient[Req, Res any](client connect.HTTPClient, url string, options ...connect.ClientOption) *connect.Client[Req, Res] {
	// Generated URLs always end with /<service>/<method>.
	procedure := "/" + path.Base(path.Dir(url)) + "/" + path.Base(url)
	_, maxRead := Envelope(procedure)
	return connect.NewClient[Req, Res](client, url, append(options, connect.WithReadMaxBytes(maxRead))...)
}
