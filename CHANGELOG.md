# Changelog

## v0.10.1

### Fixed

- A confirmed echo that a later write or delete of the same file in the
  same Apply supersedes may name its observation's own content reference
  instead of an upload. A guest that saved a file in two steps could
  otherwise leave the caller an echo it could never project, because
  neither side still held those bytes, and the caller replaced a healthy
  machine. Protocols are unchanged; hosts and clients can upgrade in
  either order.

## v0.10.0

### Changed

- Remote protocol 5 is required on both ends. Upgrade clients and hosts
  together. Process release is mandatory. An epoch-scoped revoke leaves
  a replacement untouched. An unscoped revoke targets the current ID.
- Guest protocol 7 requires rebuilt guest images. Drain the host, then
  upgrade the daemon and installed images together.
- Bootstrap installs managed releases directly and recovers an
  interrupted upgrade by replaying or rolling it back. Installations made
  by earlier installers are not migrated. A Firecracker pair already at
  the managed path is kept only when it is a supported stable version.
- Host status reports unsupported installations as invalid, and
  readiness exposes bounded operational counters, timings and backlog
  gauges.
- Hosts bound artifact storage and reclaim only unreferenced catalog
  generations. Staged and retained snapshots, template builds and
  recovery headroom are budgeted up front.
- Release disks are booted and probed on GitHub-hosted KVM runners
  before signing. Each release records kernel provenance, SPDX
  inventories, notices and a reviewed source archive.
- Built and tested with Go 1.26.12.

### Fixed

- A suspended and resumed grant can reach the host over its network
  link. Resume previously recreated the host interface with a new
  address, so guest traffic to the host timed out.
- Guest output is acknowledged in bounded windows at the delivered
  offsets, and recovered process output matches what was delivered
  before a restart.
- Suspension keeps virtual CPUs paused while saving and publishes a thaw
  only after it is durably confirmed.
- Wall-time limits stay armed until cleanup of a lost or retired grant
  succeeds, and process reservations are released only after the
  process is confirmed dead.
- Workspace uploads, renames and directory creation stay inside the
  workspace, roll back on failure and never follow symlinks.
- Subnets stay leased through suspension, recovery and cleanup.
- Decoded messages are size-limited on both wires, and grant specs and
  file streams are validated before any I/O.

## v0.9.1

### Fixed

- A single-grant watch reports a lost grant as lost. Since v0.9.0 a watch
  could instead end with a revoked event and `io.EOF` when the host listed
  grants while the loss was being recorded, on both memory and isolated hosts.

## v0.9.0

### Changed

- Managed bootstrap and upgrade use Firecracker and jailer 1.17.0.
  Recover any suspended grants with the old runtime, then drain the host
  before upgrading. Reusable templates are rebuilt. See the
  [upgrade instructions](README.md#upgrade).
- Guest protocol 6 reports the input accepted by each feed separately
  from input that the process had already accepted. Upgrade the daemon
  and installed images together. Remote protocol remains 4.
- The release catalog supports ordered parts for disks that reach the
  release asset limit. Use `execenvctl` v0.9.0 to install disks split
  across multiple assets. Older managers still support single-asset entries.
- Host configuration can bound bytes and entries staged by concurrent
  seed uploads.

### Fixed

- Original remote handles can read and revoke the same grant after a
  daemon restart. Single-grant watches deliver the original epoch's
  terminal event even when the ID is reused.
- Startup preserves ambiguous grant state. Revoke and loss cleanup
  retain ownership until VM and network destruction succeeds while
  unrelated grants continue to operate.
- Guest handshakes honor cancellation and accept only the host's vsock
  CID. Monitor signals use a verified process handle.
- Suspension saves a separate pair of snapshot files and preserves the
  template's immutable load inputs.
- Fresh bootstrap can fetch the tagged daemon, and rebootstrap
  preserves certificate-only authentication. Remote transports reject
  redirects.
- Live limit updates can clear individual device buckets, and
  projection operations honor 255-byte path components.
- Timed-out reads keep their process attachment's idle hold. Labels
  remain independent of caller and subscriber maps.

## v0.8.0

### Changed

- `WriteInput` returns an `InputWrite` with the accepted byte range
  `[From, To)`, including bytes accepted before an error. `To` is the
  input offset the method previously returned as a number.
- Remote protocol 4 requires matching clients. Upgrade remote clients
  and host daemons together.

## v0.7.0

### Changed

- Remote protocol 3 and guest protocol 5 require matching clients and
  guest helpers. Drain the host before upgrading to replace the daemon and
  any changed catalog artifacts together.
- Production hosts require a usable KVM device and cgroup v2 CPU and
  memory controllers. Cleartext remote service binds only to loopback.

### Fixed

- Workspace file operations stay inside their workspace and interrupted
  imports leave the destination unchanged.
- Control intent survives restart. Failed cleanup retains its resource
  reservation until it can be retried.
- Guest input is acknowledged after the guest writes it. Process retries,
  scoped revokes, and canceled remote streams preserve grant identity.
- Suspended grants retain their disk reservation and rearm their idle
  timer on thaw. Observation overflow preserves retained pages for replay.
- Recovery checks the saved network policy. Archives reject children of
  files, catalog removal preserves shared files, and systemd paths are
  quoted.

## v0.6.1

### Fixed

- The v0.6.0 guest agent was dynamically linked, so the fixture image
  and musl-based Images could not boot. Release binaries are now static,
  and the bake rejects guest agents that require an ELF interpreter.
- Workspace observations retain the writer's process tag when a launched
  command or its descendant exits before the guest can read its process metadata.

## v0.6.0

### Added

- `ProcessInfo.Ended` reports when a process exited and stays zero while
  the process is running.

- The `Env` interface adds `ConnectPort` and `ListPorts`. A port
  connection supports half-close and reaches the grant's IPv4 or IPv6
  loopback, including with `NetworkNone`. A refused connection returns
  `ErrRefused`. Listener discovery includes process tags when available.
- Local tests can register a listener and optional tag with
  `memory.Host.RegisterPortListener`. Remote clients now require the
  `port_connections` feature and the updated protocol. Isolated hosts
  require images baked with the matching guest helper.
- Each grant supports up to `MaxPortConns` (64) open port connections.
  Further opens return `ErrBusy`.
  `Limits.PortBytes` sets a shared limit per direction and can be changed
  on running streams through `UpdateLimits`.

### Fixed

- A port connection interrupted by grant loss reports `ErrLost`.

- Freeze and suspend pause detach grace. Process timeouts continue to
  count wall-clock time, including while the host is down. Reattaching
  cancels pending detach grace.
- Thaw gives overdue deadline signals up to two seconds before accepting
  input. Failed signals keep retrying, including a kill interrupted by a
  link close during a reconnect.
- Port connections use a sliding 256 KiB credit window in each direction.
  The host's dial timeout returns `ErrConnection`.

### Changed

- `Env.Observe` takes an `ObserveRequest` (`Fence`, `After`, `Limit`,
  `Wait`) in place of its positional arguments. With a `Wait` (at most
  `MaxObserveWait`) it holds the call until the guest has produced an
  observation after `After` or the wait has passed, and returns an empty
  page after the wait. Every host implements it: the memory host, the
  isolated host and the remote client and server, where the wait is added
  to both sides' operation timeout. `ValidateObserveRequest` checks one.
  The remote host offers it as the `observe_wait` feature, which the client
  requires. The guest link never waits: the isolated host looks again
  itself, so a freeze never queues behind a wait.
- `ExecutionObservation.ProcessTag` names the process started with
  `Processes.Start` that the change's writer descends from; a path several
  programs changed before one capture names the last. It is empty when the
  host cannot say. The guest agent maps the process behind each filesystem
  event to the tagged process it descends from through the guest kernel's
  process events; the in-memory host names it for what its shell's new
  `> path` and `>> path` redirections write. The remote host offers it as
  the `observation_tag` feature, which the client requires.
- `ProjectionMutation.Overwrite` lets a create, write or delete replace
  what the guest left at its path, unconfirmed changes included, instead
  of failing with `ErrConflict`. Every retained observation whose paths
  all lie in the replaced subtree is discarded: `ProjectionReceipt.Discarded`
  lists their host sequences, and `ExecutionObservation.DiscardedBy` names
  the overwriting journal cursor on later pages. A discarded observation
  cannot be confirmed and its content is `ErrStale`. An overwrite that
  would only half replace a guest move, or whose parent the guest removed,
  is still `ErrConflict`; a move or rename cannot overwrite
  (`ErrInvalid`). `ProjectionReceipt` is no longer comparable with `==`.
  The remote host offers it as the `projection_overwrite` feature, which
  the client requires.
- `execenvtest.Observed` has an optional `Processes`; `RunObservations`
  uses it to check `ProcessTag`, and covers waits and overwrites for every
  host. `execenvtest.Workspace` now includes `ConfirmObservationProjection`
  and `AcknowledgeObservations`. `execenvtest.FilesGuest` is a `Guest` over
  the file API, for hosts whose workspace a test cannot reach.
- `IdleSuspend` also suspends a grant its caller froze, once it has been
  idle for `IdleTimeout`; the grant keeps the caller's frozen receipt and
  thaws with its next revision. The isolated host saves the paused machine
  and restores it on thaw. The in-memory host now models a suspend instead
  of only freezing: the grant reports `GrantSuspended`, reserves only its
  disk, and its thaw is `ErrCapacity` while its CPU and memory do not fit.
- `Observe` and `ObserveProcesses` are no longer activity for the idle
  timeout, so a caller that keeps an observation wait open does not keep
  an idle grant awake.
