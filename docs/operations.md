# Operating one execution host

Use the Linux amd64 manager from the target release. Keep a verified
standalone copy outside the installed binary directory until maintenance
is complete. It can recover an interrupted upgrade even if the installed
manager still belongs to the old release.

## Install and verify

Verify the manager and release evidence independently before executing
them. After authenticating `SHA256SUMS`, capture its SHA-256 and pass it
to the manager. For example, with the verified files in the current
directory and the manager already executable, run

```sh
pin=$(sha256sum SHA256SUMS | cut -d ' ' -f1)
sudo ./execenvctl bootstrap --manifest-sha256 "$pin" --listen 127.0.0.1:8443
sudo ./execenvctl install python --manifest-sha256 "$pin"
sudo ./execenvctl status
```

The persistent flag overrides `EXECENV_MANIFEST_SHA256`. On a pinned
channel the manager checks the exact manifest bytes before trusting
binary checksums or the index digest. It rejects a missing index checksum,
changed index, malformed checksum or duplicate filename. The authenticated
index supplies the combined kernel and filesystem digest. The manager
also checks the kernel and individual disk or part checksums against the
pinned manifest, including the file boundary on cached artifacts. A later addition to a release can change the manifest. Verify
the replacement independently before changing the pin.

Without a pin, the release source remains part of the trust boundary.
A checksum downloaded from the same untrusted mirror cannot establish
publisher identity. The pin covers release downloads. Explicit local
binaries, an existing daemon and externally managed prerequisites are
the operator's responsibility. The separately downloaded runtime pair
has its own embedded checksums.

On first bootstrap use `--prefix`, `--sysconf` and `--state` for a custom
layout. Use absolute paths. Repeat a custom `--sysconf` on every command.
Repeat `--prefix` when maintaining a flat installation. Once migrated,
the manager can infer the prefix from the host configuration link.
Use the same state location for all catalog commands.

Bootstrap checks the device, cgroup support and effective formatter
before creating its lock or directories. A missing explicit formatter
fails even when `mkfs.ext4` is available on the search path.
`status` checks the same executable selection. The runtime and
supervisor lines report executable availability. Bootstrap additionally
checks runtime compatibility. These checks do not prove a guest can boot.

A rerun retains omitted bind address, device, formatter, capacity, work
directory, operator socket, TLS credentials, token and network settings.
Restore missing managed TLS files before rerunning. Use `--insecure`
only for a new loopback lab. Changing the state root requires a planned
offline migration. Drain, revoke any suspended grants after exporting
needed changes, stop the daemon and preserve a recoverable backup of its
entire inventory. Move work, images, templates and host metadata together.
Update absolute paths in the selected and rollback configurations,
including `work_dir`, `operator_socket` and image paths, before restarting.
Never leave the old and new locations serving the same inventory.

## First upgrade from a flat installation

The old daemon cannot enforce maintenance ownership. Take it offline for
this first migration. Keep new placements disabled until the checks pass.

```sh
sudo ./execenvctl drain --timeout 30m
sudo systemctl stop execenv.service
sudo ./execenvctl upgrade --manifest-sha256 "$pin"
sudo systemctl start execenv.service
sudo ./execenvctl status
```

Proceed only after a successful drain. A stopped service stays stopped
during the upgrade. In this case selection alone establishes no online
readiness. Wait for the operator socket to answer, verify `unit=active`
and check the authenticated client's `Ready` report and expected images
before returning traffic. A manually managed daemon also needs an
offline upgrade. Bring it back with its usual service supervisor.

## Subsequent upgrades

For an active managed service use the desired release's standalone manager.

```sh
sudo ./execenvctl drain --timeout 30m
sudo ./execenvctl upgrade --manifest-sha256 "$pin"
sudo ./execenvctl status
sudo ./execenvctl undrain
```

Run each step only after the preceding one has succeeded. During
maintenance a manager lock serializes mutations. A private owner holds
admission closed on the operator socket, including across restart.
A previous manual drain remains in effect after a managed restart.
`--force` can destroy non-durable grants on a catalog change. Release
changes require an empty host even when that flag is supplied. An
unresponsive running service must be recovered before proceeding.

The manager stages a complete release under
`<prefix>/lib/execenv/release-<number>`. The stable daemon, manager and
host configuration links all resolve through one `current` selector.
`previous` retains one coherent rollback release. Executables are
verified and synced before selection. Host configuration belongs to
the selected release and has mode `0600`. Catalog changes update this
configuration without replacing its front link. Keep both front links
and selectors intact. Use `upgrade` to replace installed executables.

The private maintenance record in the configuration directory follows
three phases.

| Phase | Durable meaning | Recovery |
| --- | --- | --- |
| `holding` | Admission is being closed. No new release was selected. | Release the hold, then repeat the intended command. |
| `publishing` | The manager recorded the selected and previous releases or an in-place configuration change. | Replay selection if needed, restart a previously active service and wait for its acknowledgement. |
| `confirmed` | Activation completed or the service was intentionally offline. | Finish releasing the matching hold without republishing. |

The status output shows the selected `generation` and the pending
`maintenance` phase. A managed restart has up to 90 seconds to acknowledge this maintenance
request. The daemon checks the running executable against its selected
configuration, recovers the adapter and initializes the remote server.
Only after the server reaches its accept loop does the operator socket
report startup. The manager checks the startup acknowledgement and
release identity before completing the operation. This proves server
initialization. An intentionally drained host or an empty catalog can
still be unavailable for new grants.

## Recovery

After an interrupted update, leave the record in place. Use the same
layout flags and run `sudo ./execenvctl upgrade` to finish the recorded
operation from local files. Use the standalone target manager in this
step. During the first migration the installed link may still select the
older manager. A recovered command reports
`upgraded=recovered`. Review the selected release and repeat the original
command if interruption preceded publication. Do not remove pending
records manually or redirect individual binary links.

On an empty host, `sudo ./execenvctl rollback` selects the retained
release, including its configuration and catalog. It can also reverse a
pending release activation. Review any later credential, network and
capacity changes before returning traffic. An older daemon without
startup acknowledgement support requires an offline rollback. If the
unit cannot initialize, stop it before restoring the old release.
Rollbacks do not restore changed external binaries or TLS material.

## Storage

An example fragment of the host document sets both storage limits.

```json
{
  "catalog_bytes": 68719476736,
  "snapshot_bytes": 17179869184
}
```

Zero or omission uses 64 GiB for catalog artifacts and 16 GiB for
snapshots. Negative limits are invalid. Catalog accounting uses logical
file sizes, including selected, retained and staged artifacts. A shared
kernel is charged for each generation. Allow space for both the current
and incoming release while upgrading. The manager refuses a download that
would exceed the limit. The current catalog stays selected.

Catalog files are published with mode `0644` even with creation mask
`0077`. Restrict access to the host configuration directory and its
credentials separately. The manager keeps files referenced by the
selected and rollback catalogs, saved grant records, suspended machines
and template metadata. Collection defers deletion on incomplete
inventories and refuses to run during pending maintenance.

Install, remove and release activation reconcile managed directories.
After grants end or a transfer is interrupted, `sudo execenvctl gc`
can reclaim unused managed artifacts. A directory outside the managed
layout is the operator's responsibility. A zero count can also mean
that the manager could not prove an incomplete inventory safe to collect.
