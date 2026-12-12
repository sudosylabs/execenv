# Journal and isolation validation

Record the commit, Go version, kernel, hardware, runtime version, fixture
release and host resource limits with the results. Keep input, terminal
data, identities and file contents out of the report.

## Local checks

```sh
make check
go test -race ./internal/journal ./internal/projection ./isolated ./agent
go test ./internal/procs -run '^$' -bench '^BenchmarkRetainedProcessChurn$' -benchmem -benchtime=1x -count=3
go test ./internal/projection -run '^$' -bench '^BenchmarkRetainedPlan$' -benchmem -benchtime=1x -count=5
EXECENV_JOURNAL_CYCLES=100 EXECENV_JOURNAL_ENTRIES=64 \
  go test -count=1 -v -timeout=10m ./isolated -run '^TestJournalRetentionCycles$'
GOOS=linux GOARCH=amd64 go test -exec=true -tags=isolation ./isolated
```

The process benchmark fills the terminal reservation ten times using
distinct tags and 64 KiB of output per terminal. It verifies refusal at
the limit and measures live heap after the first and last cycles. It
measures manager history and bookkeeping with synthetic processes. Guest
screens, monitor overhead and resident memory require separate sampling.

The projection benchmark distinguishes live plan size from total allocation. Compare
the same matrix and toolchain across revisions. The local retention test
drives a synthetic launcher through real journal operations and reports
Go heap samples after collection. The final command only cross-compiles
the Linux tests. A pass there provides no guest runtime evidence.

Each retention cycle moves a populated subtree, confirms and acknowledges
the observation, commits its echo, retries confirmation, overwrites an
observed edit and acknowledges the discarded events. It checks cursor
continuity and stable directory identity. Set `EXECENV_JOURNAL_ENTRIES` from
1 through 8,192 (default 2,000). Up to 32,767 cycles fit one epoch with an
initialization and two receipts per cycle. Exact retry digests and receipts
remain until epoch retirement. Compare late samples across successive runs
with the same tree size, and separate per-cycle history growth from
workspace size, cache variation and transient allocations.

## Linux identity checks

Hardware acceptance should use a filesystem with generation-bearing
file handles for the guest workspace. The Linux development fallback
requires a birth timestamp and matches it with the device and inode.
Its ability to distinguish immediate reuse depends on filesystem clock
precision. A missing birth timestamp and unavailable handles prevent a
reliable capture. An unlink concurrent with a scan instead requests a
fresh pass.

## Dedicated Linux acceptance

Run reviewed code as root on a disposable, otherwise idle Linux host with
the production isolation stack, cgroup v2, pressure accounting, networking
tools, Go and an ext4 formatter. Reserve the full jail identity range for
this test host. Use a freshly built image containing the matching guest
helper, a shell, `cat`, `head`, `sleep` and `wget`. Set
`EXECENV_FIXTURE_KERNEL` and `EXECENV_FIXTURE_ROOTFS` to the intended
artifacts. The tests exercise actual host networking and guest lifecycle
operations. Run the suites serially. Populate the Go toolchain and
module cache beforehand. The isolation and network targets use private
network and mount namespaces and verify the host forwarding setting
afterwards. The process event fixtures require a C compiler and a host
kernel with process events enabled.

```sh
make isolation
make network
make process-events
make certify
```

The isolated suite includes these focused checks.

- Two restored grants must have distinct random UUIDs, entropy samples,
  machine IDs and epochs. Both must see their own workspace and fail to
  see the other's. Local negative fixtures hold each field equal in turn.
- A busy guest must advance the Linux
  [guest CPU counter](https://man7.org/linux/man-pages/man5/proc_pid_stat.5.html)
  before freezing and after thawing. The counter must remain stationary
  across an interrupted save, adoption and a completed save. Tick resolution
  limits the shortest observable interval.
- After six seconds suspended, the host thaws the guest, starts a timed
  process and drops its connections and lock to simulate a daemon restart.
  The adopted process must retain its identity and exit within two seconds
  of its twelve-second deadline. The
  [snapshot clock option](https://github.com/firecracker-microvm/firecracker/blob/v1.17.0/src/firecracker/swagger/firecracker.yaml#L1708-L1715)
  has [platform prerequisites](https://github.com/firecracker-microvm/firecracker/blob/v1.17.0/docs/snapshotting/snapshot-support.md#L463-L472).
  The contained guest receives host wall time at thaw before accepting
  new process starts.
- An active tagged process and a loopback HTTP listener survive both host
  adoption and suspend/resume. Reconnect at the previous byte offset and
  verify the allowlisted route at each step. The network test host needs
  the fixture's preferred subnet free.

### Occupancy and retention

Choose a load that fits the test machine. Each grant requests one CPU,
256 MiB of guest memory and 512 MiB of workspace. Leave capacity for one
additional builder, monitor overhead, host cache and
[snapshot storage](snapshot-storage.md). Start small and increase only
after reviewing the pressure samples.

```sh
EXECENV_ISOLATION=1 EXECENV_LOAD_GRANTS=4 \
  go test -tags=isolation -count=1 -p=1 -v -timeout=30m ./isolated \
  -run '^TestLive(DensityDuringTemplateBuild|LoadFromOneTemplate)$'
EXECENV_ISOLATION=1 EXECENV_JOURNAL_CYCLES=100 EXECENV_JOURNAL_ENTRIES=2000 \
  go test -tags=isolation -count=1 -p=1 -v -timeout=2h ./isolated \
  -run '^TestLiveJournalRetentionCycles$'
```

The density run samples concurrent cold starts and template construction,
then observes settled occupancy. It fails if no sample includes both a
builder and a guest. The second load test measures launch latency from a
ready template. Record peak monitor RSS, total
[cgroup memory](https://docs.kernel.org/admin-guide/cgroup-v2.html#memory),
minimum host memory available, host cache, allocated workspace blocks in
bytes and the change in [memory pressure](https://docs.kernel.org/accounting/psi.html)
in microseconds. The totals overlap, so adding them double-counts memory.
The live retention run samples these host measures around the journal
cycles. Repeat with representative workloads and sustained durations
before setting an occupancy limit. A completed run establishes behavior
only at the measured size, duration and activity level.
