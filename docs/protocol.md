# Protocol semantics

The public client and daemon use the same Connect services under
`proto/execenv/v1`. Authenticate each request. Use TLS outside a private
loopback lab. Begin with Hello. Send protocol **5** and verify that
the response also specifies **5**. Every implementation must support
ReleaseProcess and include operations in GetReport. Release and build
strings are diagnostic. A version mismatch returns the feature error.

The internal guest protocol is **7**. The host checks that version and
the journal and process facilities before admission. Build images with
the matching helper. Upgrade images and binaries together as described
in [operations](operations.md).

## Failures and retries

Read the typed `ErrorDetail.sentinel` before interpreting a Connect code.
The table in [wire/errors.go](../internal/wire/errors.go) defines all
names and codes. For example, resource exhaustion can mean `capacity`,
`quota`, `busy` or `too_large`. A capacity shortfall can include the
resource, requested amount and free amount. Missing content can include
paths. Treat the message as diagnostic text. Cancellation and deadline
expiry use the corresponding transport codes. An oversized transport
envelope can lack details. Invalid port frames end the connection.

A timeout, disconnect or missing reply leaves the effect unknown.
Reconcile before issuing a conflicting operation.

| Operation | How to reconcile |
|---|---|
| Ensure | Repeat the same ID and specification. Keep the returned epoch with every handle. |
| Control | Read ControlStatus. Match ID, epoch, revision, state and confirmation. Retry the identical intent if confirmation is pending. Advance the revision to change state. Idle freeze can preserve the last revision. |
| RevokeGrant | An empty epoch targets the ID including a pending Ensure. A supplied epoch targets that occupancy alone and is safe to repeat after replacement. |
| Fenced revoked Control | The server synchronously retains exact confirmed terminal replies in a FIFO of 4,096 entries. Replacement, explicit forgetting, eviction or server restart can end replay earlier. Maintain a caller journal. |
| Projection | Retry the same command identity and contents under its valid fence. Use the returned cursors and discarded sequences. Confirm accepted observations separately and acknowledge only durable work. Resynchronize after lost history. |
| File transfer | Resume a named transfer at its reported offset. Preserve publication preconditions. A staged upload alone grants no permission to publish under an older revision. |
| Process | Query the tag and verify the process identity after an uncertain start. Reconcile output at independent absolute byte offsets. Signals do not have a replay key. |

A lost epoch returns `lost` until revoked. Rebuild from caller-owned
durable state under the replacement epoch. A watch first returns current
state and coalesces later changes within an epoch. Terminal revisions
belong to the ending epoch even on immediate ID reuse. A host watcher
with over 4,096 pending epochs receives `lagged`. Reopen it for a fresh
snapshot. For the process log, resume after the acknowledged sequence.

## Streams and input

* AttachProcess begins with an attached acknowledgement. The opening
  deadline covers headers and this message. After success, the Go
  attachment lives until close, termination or loss of the client.
  Closing it detaches. Keep a cursor per output stream and advance it
  only for delivered bytes or an explicit truncation range. A broken
  stream alone gives no exit status. Screen returns an offset usable
  for attachment. The guest sends output in bounded windows. Each new
  request acknowledges only the offsets already copied to the host.
  A checkpoint continues the stream and never signals process exit.
  If the host stops reading output, the guest stops reading the process's
  pipe once the bounded window fills, blocking the process without losing
  output.
* WriteInput addresses bytes at an absolute offset. Overlap is skipped.
  A gap conflicts. Success returns the newly accepted half-open range
  `[from, offset)`. On error, look for decimal unsigned 64-bit metadata
  `Execenv-Input-From` and `Execenv-Input-Offset` with the same meaning.
  Equal ends mean no new bytes. If the range is unknown, retry the same
  bytes at the original offset for that process. The Go client splits
  large requests into at most 1 MiB per call to the service.
* ReleaseProcess takes a fence and the original tag, PID and exact
  start time. An absent tag succeeds. A replacement conflicts. A live
  process, unfinished output drain or attached reader returns `busy`.
  Close readers before retrying.
* A client upload starts with exactly one header, then nonempty chunks
  of at most 64 KiB. End the stream cleanly to finish. Use the explicit
  WriteFile abort frame on a source error. Close response bodies and
  watches promptly when done.

## Limits

Clients and handlers apply [per-method envelope bounds](../internal/rpclimits/limits.go)
to encoded and decompressed messages before application validation.
The default is 64 KiB per request and 4 MiB per reply. Large list and
projection responses can reach 64 MiB. File and upload frames reserve
1 KiB above a 64 KiB chunk for framing. Port frames use their own smaller
bound. Projection metadata, process specifications and retained data
also have separate [contract limits](../README.md#limits). A stream of
small messages remains subject to workspace and grant budgets.
