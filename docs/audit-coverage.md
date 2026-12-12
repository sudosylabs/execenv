# Production readiness review map

The IDs below identify the 53 findings in the review of v0.9.1. Each row
names the behavior to preserve and a place to start verifying it. The
last section separates machine and release acceptance from local tests.

## Control and recovery

See [transition ownership](lifecycle.md) for intent, effect, confirmation
and compensation, including the lock ordering and operational counters.

| ID | Change | Regression coverage |
|---|---|---|
| L01 | Capture the published link and enumerate a stable recovery inventory before asynchronous teardown. | [Restart and publication](../isolated/restart_test.go) |
| L02 | Keep local gates closed through confirmation, recontain uncertain thaw and stop on failed pause. | [Failure schedule](../isolated/transition_test.go) |
| L03 | Keep execution paused during a save, including retries. | [Save interruption and guest CPU ticks](../isolated/freeze_counter_isolation_test.go), requires hardware |
| L04 | Persist a restore checkpoint before execution can advance the saved disk. | [Restore boundaries](../isolated/restore_boundary_test.go) |
| L05 | Latch expiry per epoch, keep deadlines armed and retry failed retirement. | [Wall expiry](../isolated/transition_test.go) |
| L06 | Preserve reservations through uncertain identity and exit observations. | [Linux process identity and polling](../isolated/signal_linux_test.go) |
| L07 | Recover the original terminal loss cause. | [Lost epoch restart](../isolated/restart_test.go) |
| L08 | Publish exact revoked receipts synchronously within a bounded replay window. | [Remote registry and original handle](../remote/registry_test.go) |
| L09 | Deliver the causal terminal revision for the ending epoch across ID reuse. | [Grant hub](../internal/grants/hub_test.go) |
| L10 | Enforce the same closed gate for new reads, attachments and writes across adapters. | [Operation matrix](../execenvtest/state.go) and [daemon restart certification](../daemon/certify_isolation_test.go) |

## Files and projections

| ID | Change | Regression coverage |
|---|---|---|
| F01 | Advance the guest fence and revalidate staged publication under the same lock. | [Cross-adapter publication](../execenvtest/publication.go) |
| F02 | Stop workload writers while checking and publishing filesystem changes. | [File operations](../internal/files/files_test.go) and [publication](../execenvtest/publication.go) |
| F03 | Verify protected paths against actual guest state even if the watcher was silent. | [Missed writes](../internal/journal/watch_test.go) |
| F04 | Keep rollback material outside movable workspace subtrees. | [Nested moves](../internal/journal/tree_test.go) |
| F05 | Follow retained identities across ancestor moves. | [Observation reads](../internal/journal/content_test.go) |
| F06 | Roll back failed initialization and distinguish uncertain rollback from a clean quota failure. | [Seed and quota failures](../internal/journal/seed_test.go) |
| F07 | Pin active bodies and reclaim expired or rejected content independently of later mutations. | [Storage lifecycle](../internal/journal/store_test.go) |
| F08 | Check every rebased path and restore newly created ancestors on failure. | [Move, import and directory limits](../internal/files/files_test.go) |
| F09 | Invalidate observation state and wake waiting readers after ignore rule changes. | [Ignore conformance](../execenvtest/ignore.go) |
| F10 | Detach mutable discarded sequences from saved receipts. | [Projection receipt tests](../internal/projection/state_test.go) |
| F11 | Resolve duplicate seeds before consuming a new source. | [Shared seed tests](../execenvtest/seeds.go) |
| F12 | Index identities and paths, use mutation deltas and share the prepared physical batch across validation and publication. | [Projection model](../internal/projection/model_test.go) and [benchmark matrix](../internal/projection/bench_test.go) |

The [plan](../internal/projection/plan.go) carries journal order,
identity changes, overwrite intent and confirmation echoes into physical
preparation. Keep the affected paths, disk effects and observation
discards aligned when adding a mutation.

## Processes and protocol

Read the [protocol guide](protocol.md) for compatibility, typed failures,
uncertain replies, cancellation and retention.

| ID | Change | Regression coverage |
|---|---|---|
| P01 | Establish actual retained offsets during adoption and surface truncation. | [Transcript model](../internal/procs/recovery_model_test.go) and [rolled output](../agent/adopt_test.go) |
| P02 | Wait for local history to reach the returned screen offset. | [Screen and history](../internal/procs/procs_test.go) |
| P03 | Apply the opening deadline through headers and acknowledgement. | [Remote attachment opening](../remote/run_open_test.go) |
| P04 | Reconcile interrupted output without synthesizing an exit. | [Guest output interruptions](../agent/run_stream_test.go) |
| P05 | Refuse starts after recorder failure, drain retained events and report unavailability. | [Recorder failure](../agent/adopt_test.go) |
| P06 | Track the last thread before publishing exit. | [Thread tracking](../agent/process_test.go) and [Linux connector](../agent/process_linux_test.go) |
| P07 | Signal the session's enumerated jobs and propagate failures. | [Session tests](../agent/session_unix_test.go) |
| P08 | Use the selected signal consistently in development status and process events. | [Signal agreement](../memory/procs_signal_test.go) |
| P09 | Reserve history, cells, metadata and retained instances through reader closure or explicit release. | [Budgets](../internal/procs/budget_test.go) and [tag churn](../internal/procs/retention_bench_test.go) |
| W01 | Bound encoded and decoded messages on both services. | [Envelope limits](../internal/wire/limits_test.go) |
| W02 | Reject missing specs and nil streams before use. | [Missing specs](../remote/missing_test.go) and [nil bodies](../execenvtest/publication.go) |
| W03 | Specify scoped revoke, partial input and mandatory release. | [Handshake](../remote/auth_test.go) and [process contract](../execenvtest/run.go) |
| W04 | Bound receipt, watcher and transfer bookkeeping. | [Registry](../remote/registry_test.go), [watch backlog](../internal/grants/hub_test.go) and [transfer locks](../internal/files/files_test.go) |

## Isolation and operations

See [storage](snapshot-storage.md), [host maintenance](operations.md)
and [release evidence](release-acceptance.md) before deployment.

| ID | Change | Regression coverage |
|---|---|---|
| H01 | Acquire exclusive machine ownership before production recovery and inject test dependencies before construction. | [Linux ownership](../isolated/ownership_linux_test.go) |
| H02 | Require deliberate opt-in and a private namespace for the live filter proof. | [Test targets](../Makefile) and [network proof](../isolated/network_live_linux_test.go) |
| H03 | Budget retained files, staging overlap, template construction and recovery headroom. | [Snapshot capacity](../isolated/snapshot_budget_test.go) |
| H04 | Admit only representable memory and processor shapes. | [Machine feasibility](../isolated/feasibility_test.go) |
| H05 | Allocate a free subnet and recover suspended leases. | [Lease lifecycle](../isolated/leases_test.go) |
| H06 | Check identity, entropy and workspace independence separately. | [Negative controls](../isolated/template_identity_test.go) and [template boots](../isolated/template_isolation_test.go) |
| H07 | Give development storage explicit ownership and retire test fixtures. | [Memory host](../memory/memory.go) and shared test host cleanup |
| O01 | Preserve omitted bootstrap settings and verify credential files. | [Bootstrap](../internal/ctl/bootstrap_test.go) |
| O02 | Serialize maintenance, prevent conflicting admission changes and include pending images. | [Operator](../daemon/operator_test.go) and [drain tests](../internal/ctl/drain_test.go) |
| O03 | Stage coherent generations, persist selection, require online readiness and support replay or rollback. | [Publication boundaries](../internal/ctl/generation_test.go) and [daemon identity](../daemon/generation_test.go) |
| O04 | Normalize installed artifact modes even under a restrictive umask. | [Artifact permissions](../internal/ctl/artifacts_unix_test.go) |
| O05 | Limit catalog storage and preserve referenced and rollback generations. | [Catalog collection](../internal/ctl/reclaim_test.go) |
| O06 | Share effective executable resolution for preflight, diagnostics and runtime. | [Bootstrap options](../internal/ctl/bootstrap_test.go) |
| O07 | Require Go 1.26.12 or newer. | [Module](../go.mod), host and Linux vulnerability scans |
| O08 | Require matching production kernel provenance and configuration. | [Release input checks](../scripts_release_test.go) |
| O09 | Keep catalog digests out of routine build and operator output. | [Release diagnostics](../scripts_release_test.go) |
| O10 | Produce inventories, notices and signed evidence, require reviewed corresponding source. | [Evidence checks](../scripts_release_test.go), independent distribution review required |
| O11 | Restore toolchain search paths and require per-image execution checks. | [Guest environment](../agent/run_environment_test.go) and [image acceptance](../scripts/testdata/acceptance/main.go) |

## Acceptance outside ordinary tests

[Validation](validation.md) describes the required fixtures and recorded
measurements. These questions need results from the deployment hardware.

* **Q01** covers guest clock alignment and process deadlines after restore
  and a subsequent daemon restart.
* **Q02** measures host CPU, memory, storage and pressure as occupancy
  increases during template construction.
* **Q03** exercises an active process, stream offsets and network service
  through adoption, suspension and resume.
* **Q04** repeats moves, confirmations, acknowledgement and overwrite
  with larger trees. Exact retry records live until the epoch ends.
  A short heap sample cannot establish steady-state memory use.

Complete the dedicated isolation, network and certification runs, then
exercise service activation and recovery on an expendable installation.
The release workflow also requires actual boot receipts for the disks
being published, verified source availability and a distribution owner.
