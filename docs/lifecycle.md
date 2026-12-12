# Grant lifecycle and diagnostics

An ID names a slot. An epoch identifies one occupancy of that slot. The
owner of a callback, timer, attachment or cleanup action must check the
epoch or environment pointer before touching a slot that can be reused.

## State transitions

`internal/control.State` serializes fenced effects, idle transitions and
terminal decisions for one epoch. The isolated adapter installs the
receipt writer before publication. A receipt records the highest intent
and a separate confirmation bit. The initial running revision is zero.
An exact confirmed retry returns the saved receipt. A different state
at that revision or an older revision conflicts.

| Source and request | Effect and durability boundary | Failure and recovery |
|---|---|---|
| Vacant, Ensure | Reserve capacity and address, start and verify, persist identity, publish the environment and start observers | Release provisional resources only after cleanup. Concurrent identical requests share the result. |
| Running, higher running revision | Save intent, advance the guest fence under the publication lock, save confirmation | Reconcile an unconfirmed revision before continuing. Earlier staged bodies must revalidate before publishing. |
| Running, freeze | Save intent, close gates, quiesce guest, pause execution and confirm stopped threads, save confirmation | Leave the gate closed on failure. Retry control to complete the effect. Idle freeze retains the revision. |
| Confirmed frozen, idle suspend | Reserve storage, save memory with virtual CPUs paused, publish suspended state, stop the monitor and return compute | Preserve disk and address reservations. A failed save stays frozen. Legacy signal-only pauses require a thaw and fresh freeze before saving. |
| Suspended, running | Reserve compute, prepare the saved machine, durably record its identity and restoration in progress before allowing execution | Before that checkpoint the saved pair is reusable. After it, never replay the saved memory against a possibly advanced disk. An ambiguous restart becomes lost. |
| Frozen or restoring, running | Resume behind closed local gates, advance guest fence, restore the guest clock and reopen, reconcile processes, persist confirmation, publish local availability | On failed confirmation, close gates, request quiescence and pause again. Attempt stop if pause fails. Rewrite unconfirmed intent because replacement may have succeeded before a sync failure. |
| Occupied, revoke or wall expiry | Serialize terminal intent, stop, clear storage, release reservations and retire the epoch | A wall deadline latches before cleanup and forces a stop attempt even if intent persistence fails. Retry retirement with backoff. A failed manual revoke leaves the deadline armed. |
| Unexpected loss | Persist loss, stop and clean up, retain the epoch and reason | Return `ErrLost` across restart until revoke clears the record. Keep resources reserved if cleanup is uncertain. |

A process observation error does not establish death. During recovery
the host verifies the recorded identity and policy and obtains exclusive
ownership before cleanup. It adopts compatible confirmed machines and
independently handles reusable suspended state, revoked state and loss.
Only after rebuilding the inventory does it start timers and link
observers. See [storage accounting](snapshot-storage.md) and
[maintenance and migration](operations.md).

## Ownership and ordering

* The remote registry mutex protects short map operations. Drop it before
  waiting for the per-ID gate or calling the host. Ensure, revoke and
  terminal replay use that gate. An unfenced revoke can cancel an Ensure.
* The isolated host mutex protects inventory and reservations. Capture
  links and pointers before launching observers. Release the inventory
  lock before waiting on epoch control, stopping a machine or making RPCs.
* The cleanup mutex serializes retirement and loss. Check the current
  environment under the inventory lock, release that lock, then enter
  control. A fenced revoke releases control before entering retirement.
  Inside a transition use the environment mutex for short snapshots.
  Use `Peek` for a nonblocking receipt while collecting host state.
* Receive large bodies into staging outside the guest server lock. Never
  wait for a transfer lock under that lock. Reacquire the server lock,
  bind the current fence and stop writers for the final filesystem
  preconditions and publication. Keep rollback data outside the projected
  tree. Register staged journal content under the same fence as Apply.
* The grants hub serializes snapshot comparisons. Producers may poke it
  under their own locks. Keep slow readers off the publication path.
  Record the terminal fence before the epoch leaves the inventory.

## Verification

Use the shared operation matrix in `execenvtest/state.go` to check frozen,
suspended, lost and revoked behavior. Inject fake launch, attach and probe
dependencies at construction, before recovery has any effects. For a
specific interruption, register `faulttest.Schedule.At` or `Fail` before
starting workers and call `Hit` at the adapter seam. Occurrences start at
one per event. Use channels for precise ordering and check both the
returned result and recovered state. Test both sides of replacement
when a directory sync can fail.

## Interpreting Ready

`Report.Operations` is a host snapshot. Counters start over with the host.
Timing totals use elapsed nanoseconds and can overlap. Compare successive
samples from the same host instance. Older peers can omit all fields.

* `Transitions`, `UnconfirmedTransitions` and `TransitionNanos` cover
  control commits. Check `UnconfirmedGrants` for current reconciliation
  work before retrying an exact request.
* `CleanupAttempts`, `CleanupFailures`, `CleanupRetries` and
  `CleanupNanos` reveal repeated retirement work. Inspect remaining
  ownership and free storage before intervening.
* `CapacityRefusals` and `RefusedAdmissionNanos` cover admission failures
  for capacity or quota. Compare with reported free resources.
* `RecorderReadFailures` and `RecorderReadNanos` describe process log
  reads. Investigate connection, availability and lag errors separately.
* `ObservationScans` and `ObservationScanNanos` cover journal scans.
  `PendingObservations` sums positive differences between the most
  recently observed and acknowledged cursors of held grants. It can lag
  guest activity until the next successful read.

Keep operational metrics aggregate. Never add caller identities, paths,
credentials, content, process streams or catalog digests as labels.
