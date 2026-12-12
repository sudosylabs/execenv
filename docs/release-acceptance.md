# Release acceptance

The tag workflow runs `make check` at the tag commit and checks compatibility with
v0.9.1 before stamping either binary. The pinned baseline commit is
`14de579135d4cba4543983e9e90df3b8f917372d`. With that tag available locally,
`scripts/check-compatibility` compares the schemas and builds a loopback
fixture against both trees. Each client exercises the other daemon's
handshake, grant lifecycle, process output, exit and error details. The current
client also checks the optional release operation against the older server.

## Production prerequisites

Use protected version tags and restrict the two environments below to trusted
release workflows and maintainers. A pull request only bakes a fixture with a
dummy kernel. It cannot satisfy production acceptance.

1. Configure HTTPS secrets `KERNEL_URL` and `KERNEL_CONFIG_URL`. Independently
   review the exact versioned binary and its matching build configuration.
   Put their digests and the corresponding public source location in the
   repository variable `KERNEL_PROVENANCE_JSON`. The production job fails if
   either download, digest check or required built-in option fails.
2. Provide an ephemeral, dedicated Linux x86-64 runner labelled
   `execenv-acceptance` in the protected `catalog-acceptance` environment.
   It needs working virtualization, Python 3, the host runtime and supervisor,
   the ext4 formatter and permission to run the acceptance executable through
   noninteractive sudo. Give each runner an isolated machine and destroy it
   after its job, including on failure. Restrict its runner group to the
   approved workflows. Never run pull-request code there.
3. Require the distribution owner to approve `distribution-review` after
   checking the inventories, notices and corresponding source archive.
   Set its environment variable `RELEASE_REVIEW_JSON` for the precise tag
   commit. Use a public team alias for the reviewer. The archive URL must be
   a durable, publicly retrievable HTTPS location without credentials or
   query parameters. The workflow downloads it and checks the reviewed
   digest before signing.

## Runner storage

The tag workflow uses Ubuntu 24.04 for assembly and publication by default.
Set repository variable `RELEASE_RUNNER` to a trusted larger Linux x86-64
runner label if needed. The optional universal image requires an explicit
large Linux x86-64 runner label when dispatched. Use a disposable runner
with Docker and the same build tools as the other image jobs.

After pulling the source, budget three times its uncompressed size for
the exported tree and filesystem, plus at least 1 GiB for metadata and tools.
The bake checks again after extracting the tree. Hardware acceptance needs
space for the logical disk and a separate working area for the test grant.
Assembly checks free space before downloading disks. It counts every logical
byte even when the baked file is sparse, adds another copy for disks at or
above the 2 GiB split threshold, and reserves 1 GiB for other assets.
The packager checks remaining space again before writing any parts.

Example records use placeholders that fail validation until replaced.

```json
{
  "version": "6.12.1",
  "kernel_sha256": "<64 lowercase hexadecimal characters>",
  "config_sha256": "<64 lowercase hexadecimal characters>",
  "source_url": "https://example.org/kernel/6.12.1/source.tar.xz"
}
```

```json
{
  "commit": "<40 lowercase hexadecimal characters>",
  "reviewer": "distribution-team",
  "source_url": "https://example.org/releases/v1.2.3/sources.tar.zst",
  "source_sha256": "<64 lowercase hexadecimal characters>",
  "components": ["execenv", "execenvctl", "vmlinux", "fixture", "python", "node", "go", "java"]
}
```

## Evidence to review

Each bake resolves the declared image tag to a registry digest, builds from
that immutable reference, records the recipe, init, agent and kernel digests,
and scans the final filesystem tree. The release includes the original kernel
configuration, input records, SPDX inventories, collected notices, reviewed
source locations and this project's license and notice. The default-image job
requires its own review covering `default`. Launch it from the same release tag
and use that tag for the workflow input. It verifies the original signed
manifest and reuses the authenticated guest binary and kernel.

The hardware job checks the kernel and filesystem digests before booting
each disk as an isolated grant. It checks the
workload identity, writable scratch, workspace, toolchain discovery and
expected output. It runs Python and Node interpreters, compiles and runs Go
and Java, checks the default image with Python and checks the small fixture
with its shell. After a successful probe it rechecks the disk and records its
logical size, digest, commit and provenance digest in `<image>.acceptance.json`.
Before signing, the workflow streams the actual release files in catalog order
and checks both the disk digest against that record and the combined kernel
and disk digest against the catalog. The manifest covers the acceptance
record and provenance. Missing hardware, probes or evidence block publication.

Inventory and notice collection are aids to the responsible reviewer. Compare
the resulting package versions against the source archive, including the
kernel, patches, build scripts, toolchains and bundled dependencies. Resolve
unidentified packages, missing notices, redistribution restrictions and any
source-delivery or preservation requirements with the licensing contact
before approval. A passing job alone cannot establish legal compliance.

## Verify the manifest

Obtain the expected tag commit through an independently trusted release
channel. Verify the manifest against that identity before using its contents.
Use `default.yml` for a manifest augmented by the default-image workflow.
Keep the original `release.yml` identity for the original signed pair.

```sh
repo=sudosylabs/execenv
gh attestation verify SHA256SUMS --repo "$repo" \
  --signer-workflow "$repo/.github/workflows/release.yml" \
  --source-ref "refs/tags/$TAG" --source-digest "$EXPECTED_COMMIT"
sha256sum --status -c SHA256SUMS
export EXECENV_MANIFEST_SHA256="$(sha256sum SHA256SUMS | cut -d' ' -f1)"
```

Run the checksum check in a directory containing the complete asset set.
The manifest and its signed subjects are public integrity metadata. Keep
digests and digest-bearing filenames out of routine build and operator logs.
The optional image workflow publishes its index last and retains the original
authenticated manifest and index under the `.before-default` suffix for retry.

## Tool maintenance

External actions are pinned to full commit IDs. Compare proposed updates
against the upstream tags for [checkout](https://github.com/actions/checkout/releases),
[setup-go](https://github.com/actions/setup-go/releases),
[upload-artifact](https://github.com/actions/upload-artifact/releases),
[download-artifact](https://github.com/actions/download-artifact/releases)
and [attest](https://github.com/actions/attest/releases). The inventory tool
pin is checked against the [Syft v1.57.2 release](https://github.com/anchore/syft/releases/tag/v1.57.2).
Review [GitHub's attestation guidance](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations)
when changing identity verification or workflow permissions.
