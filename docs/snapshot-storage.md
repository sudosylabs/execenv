# Snapshot storage

Set `snapshot_bytes` on each host to cover retained machine snapshots,
templates and space for the next save. The default is 16 GiB. Workspace
reservations remain visible as `DiskBytes` for the whole grant lifetime.
Configure both budgets on the work directory's filesystem and allow
separately for images, seeds, logs and other users of that filesystem.

Allow 1 MiB per grant for control metadata and 16 MiB of shared recovery
headroom. Each save needs the guest's full configured memory plus 16 MiB
for monitor state and publication. A template build also needs 64 MiB
for its temporary workspace. Count the previous generation until it has
been removed, even after a grant thaws. A running machine can still hold
the input files through links.

The host inventories stored files at startup and again before admission.
Logical sizes count even for sparse files. Hard links within the managed
directories count once per underlying file. Concurrent operations retain
their staging reservations through cleanup. This conservative check can
defer a second build while the first is still publishing.

The host checks available filesystem space in addition to the configured
budget. Both checks are admission controls. An unrelated process can still
consume space after admission. Reserve the filesystem for the host or
enforce filesystem quotas when other writers share it.

After a restart, a lower budget leaves existing grants available for
recovery. New saves, template builds and grant admissions wait for room
or return a capacity error. A refused save leaves the machine frozen
with its compute reservation. Free space by retiring unused grants, or
increase provisioned storage and the configured budget. Avoid removing
live machine files by hand.

## Saved guest addresses

Each allowlisted grant keeps its link subnet while suspended. The host
has 200 possible subnets. New grants try another free subnet if the
preferred one is busy. A resumed guest must use the address recorded
in its saved state. A conflict with another host interface prevents
thaw until that conflict is resolved. Retirement returns the lease to
the pool after cleanup succeeds.

Suspension removes the grant's host tap and resume creates it again.
The subnet also fixes the tap's hardware address, so the resumed guest
reaches the host at the address it already resolved and doesn't have
to wait for its neighbour entry to expire.

Recovery reconstructs leases before granting new addresses. A missing
lease or conflicting claims stop recovery with a network error and
preserve the records.
