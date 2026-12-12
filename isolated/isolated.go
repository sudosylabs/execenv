// Package isolated is an execenv host that occupies each grant in its own
// microVM. Exported names describe isolation, not a particular hypervisor.
package isolated

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/capacity"
	"github.com/sudosylabs/execenv/internal/control"
	"github.com/sudosylabs/execenv/internal/grants"
	"github.com/sudosylabs/execenv/internal/hoststats"
	"github.com/sudosylabs/execenv/internal/lifetime"
	"github.com/sudosylabs/execenv/internal/procs"
	"github.com/sudosylabs/execenv/internal/seed"
)

var (
	_ execenv.Host = (*Host)(nil)
	_ execenv.Env  = (*environment)(nil)
)

// Image is one catalog entry. Kernel and Rootfs are local paths to the
// read-only boot artifacts. Hash is the lowercase hex SHA-256 of the
// kernel file followed by the rootfs file. Images are never pulled.
type Image struct {
	ID     execenv.Image
	Kernel string
	Rootfs string
	Hash   string
}

// Config constructs an isolated host. Each grant runs in a microVM, and the
// host fails closed without usable virtualization hardware. A guest whose
// helper cannot serve the native journal is refused.
//
// Device, Runtime, and Supervisor are operator paths to the virtualization
// device, the machine monitor, and its jail supervisor. Empty values use
// platform defaults. Those defaults live in the probe, not in this type.
type Config struct {
	Images     []Image
	WorkDir    string
	Device     string
	Runtime    string
	Supervisor string
	// Capacity is the host's totals. CPUMillis already includes the
	// operator's overcommit; memory is never overcommitted. Defaults is
	// what a Spec's zero Resources fields mean, and GrantMax the most one
	// grant may ask for (zero fields: the totals). Each grant's sparse
	// writable workspace disk is its DiskBytes; it holds the projected tree
	// and the shell's scratch home and is removed on revoke and on
	// stale-grant cleanup.
	Capacity execenv.Resources
	Defaults execenv.Resources
	GrantMax execenv.Resources
	// Mkfs is the ext4 formatter used for workspace disks. Empty uses
	// mkfs.ext4 from PATH.
	Mkfs string
	// JailUIDBase is the first of 65536 host uids (and gids) handed to
	// jailed microVM monitors, one per live grant. Zero uses 2000000000.
	// Nothing else on the host may use the range: a restarted host kills
	// every process running under it.
	JailUIDBase int
	// Allow is the host's IPv4 dests. Grants cannot add dests. Empty
	// means this host does not offer NetworkAllowlist.
	Allow []string
	// Shapes are the machine sizes templates are built in, for every
	// image. Empty builds none: every grant boots.
	Shapes []Shape
	// SeedStagingBytes and SeedStagingEntries cap concurrent seed staging.
	// Zero uses the defaults of 4 GiB and 100,000 manifest entries.
	SeedStagingBytes   int64
	SeedStagingEntries int64
	// SnapshotBytes bounds retained and staged snapshots, templates,
	// grant metadata and recovery headroom. Zero selects 16 GiB.
	SnapshotBytes int64
}

// Host occupies grants as isolated microVMs.
type Host struct {
	metrics hoststats.Counters
	mu      sync.Mutex
	cfg     Config
	images  map[execenv.Image]*imageRecord
	pool    *capacity.Pool
	seeds   *seed.Store
	probe   func() error
	launch  launcher
	attach  attacher
	grants  map[execenv.ID]*environment
	pending map[execenv.ID]*ensureCall
	// hub follows the grants for the grant calls and watches.
	hub *grants.Hub
	// lost holds each grant whose environment ended without a revoke until
	// the caller revokes it, so Ensure cannot silently start it afresh.
	lost      map[execenv.ID]*environment
	lostCount int
	draining  bool
	lock      *hostLock
	templates *templates
	snapshots *snapshotBudget
	links     subnetPool
}

type ensureCall struct {
	epoch   string
	ownsDir bool
	spec    execenv.Spec
	done    chan struct{}
	cancel  context.CancelFunc
	env     *environment
	err     error
}

// New returns an isolated host. Construction does not require the isolation
// device to be present; Ready and Ensure re-check and fail closed if it is
// gone. That lets a daemon start and report unusable instead of crashing.
func New(cfg Config) (*Host, error) {
	return configuredHost(cfg, func() error { return probePlatform(cfg) }, newProcessLauncher(cfg), allowAttacher{})
}

func configuredHost(cfg Config, probe func() error, launch launcher, attach attacher) (*Host, error) {
	if cfg.WorkDir == "" {
		return nil, execenv.Error("isolated", execenv.ErrInvalid)
	}
	if _, err := parseAllow(cfg.Allow); err != nil {
		return nil, execenv.Error("isolated", execenv.ErrInvalid)
	}
	shapes := map[string]bool{}
	for _, s := range cfg.Shapes {
		if !validShape(s) || shapes[s.Name] {
			return nil, execenv.Error("isolated", execenv.ErrInvalid)
		}
		shapes[s.Name] = true
	}
	pool, err := machinePool(&cfg)
	if err != nil {
		return nil, execenv.Error("isolated", err)
	}
	images := make(map[execenv.Image]*imageRecord, len(cfg.Images))
	for _, image := range cfg.Images {
		if image.ID == "" || image.Kernel == "" || image.Rootfs == "" || !ValidDigest(image.Hash) {
			return nil, execenv.Error("isolated", execenv.ErrInvalid)
		}
		if _, dup := images[image.ID]; dup {
			return nil, execenv.Error("isolated", execenv.ErrInvalid)
		}
		images[image.ID] = newImageRecord(image)
	}
	return newHost(cfg, pool, images, probe, launch, attach)
}

// newHost serves cfg.WorkDir with launch. Under the work directory lock it
// adopts the grants a previous host left running and releases the rest
// (jailed monitors, mounts, grant links), before any caller can reach it.
func newHost(cfg Config, pool *capacity.Pool, images map[execenv.Image]*imageRecord, probe func() error, launch launcher, attach attacher) (*Host, error) {
	lock, err := lockHost(cfg.WorkDir, launch)
	if err != nil {
		return nil, execenv.Error("isolated", err)
	}
	snapshots, err := openSnapshotBudget(cfg.WorkDir, cfg.SnapshotBytes)
	if err != nil {
		_ = lock.Close()
		return nil, execenv.Error("isolated", err)
	}
	h := &Host{
		snapshots: snapshots,
		cfg:       cfg,
		images:    images,
		pool:      pool,
		probe:     probe,
		launch:    launch,
		attach:    attach,
		grants:    make(map[execenv.ID]*environment),
		pending:   make(map[execenv.ID]*ensureCall),
		lost:      make(map[execenv.ID]*environment),
		lock:      lock,
	}
	h.hub = grants.New(h.grantSnapshot)
	seeds, err := seed.Open(filepath.Join(cfg.WorkDir, "seeds"), seed.Budget{Bytes: cfg.SeedStagingBytes, Entries: cfg.SeedStagingEntries})
	if err != nil {
		_ = lock.Close()
		return nil, execenv.Error("isolated", err)
	}
	// The launcher is read when a seed is put, not now, so the one serving
	// grants is the one that builds their seeds.
	seeds.Prepare = func(ctx context.Context, stage string, reserve func(int64) error) error {
		if p, ok := h.launch.(seedPreparer); ok {
			return p.prepareSeed(ctx, stage, reserve)
		}
		return nil
	}
	h.seeds = seeds
	h.mu.Lock()
	err = h.recover(context.Background())
	h.mu.Unlock()
	if err != nil {
		_ = lock.Close()
		return nil, execenv.Error("isolated", err)
	}
	h.startTemplates()
	return h, nil
}

// Capabilities reports that this adapter isolates grants.
func (h *Host) Capabilities() execenv.Capabilities {
	return execenv.Capabilities{Isolated: true}
}

// ImagesInUse are the images live grants were started from. The operator
// tool refuses to remove one.
func (h *Host) ImagesInUse() []execenv.Image {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := map[execenv.Image]bool{}
	var out []execenv.Image
	for _, env := range h.grants {
		if !seen[env.spec.Image] {
			seen[env.spec.Image] = true
			out = append(out, env.spec.Image)
		}
	}
	for _, pending := range h.pending {
		if image := pending.spec.Image; !seen[image] {
			seen[image] = true
			out = append(out, image)
		}
	}
	return out
}

// DurableGrants is true: a restarted host adopts the grants it held.
func (h *Host) DurableGrants() bool { return true }

// SetDraining starts or stops draining. A draining host keeps serving the
// grants it holds, including Ensure of one of them, refuses new grants with
// execenv.ErrDraining, and reports Usable false with
// execenv.ReasonDraining. It is operator control for the daemon, not part
// of the execenv.Host contract.
func (h *Host) SetDraining(on bool) {
	h.mu.Lock()
	h.draining = on
	h.mu.Unlock()
}

// OccupiedGrants includes failed cleanup for the operator's drain boundary.
func (h *Host) OccupiedGrants() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.pending) + len(h.grants)
}

func (h *Host) retainedLossesLocked() int {
	count := 0
	for id := range h.lost {
		if h.grants[id] != nil {
			count++
		}
	}
	return count
}

// Ready fails closed (Usable=false) when isolation is missing or the host
// is draining. Images is only the ids whose kernel and rootfs are on disk
// and whose Hash matches. One bad file does not hide the rest of the
// catalog.
func (h *Host) Ready(ctx context.Context) (execenv.Report, error) {
	if err := ctx.Err(); err != nil {
		return execenv.Report{}, execenv.Error("ready", err)
	}
	usable := h.probe() == nil
	reason := ""
	if !usable {
		reason = execenv.ReasonUnavailable
	}
	h.mu.Lock()
	images := h.snapshotImages()
	held := len(h.pending) + len(h.grants) - h.retainedLossesLocked()
	lost, draining := h.lostCount, h.draining
	stats := h.metrics.Snapshot()
	for _, e := range h.grants {
		r, _ := e.control.Peek()
		e.stats.AddTo(&stats, r)
	}

	h.mu.Unlock()
	if usable && draining {
		usable, reason = false, execenv.ReasonDraining
	}
	// Hash files outside the lock so a large or odd rootfs cannot stall
	// every other grant on this host.
	networks := []execenv.Network{execenv.NetworkNone}
	if len(h.cfg.Allow) > 0 {
		networks = append(networks, execenv.NetworkAllowlist)
	}
	report := execenv.Report{Operations: stats, Usable: usable, Reason: reason, Images: verifiedIDs(images), Networks: networks, Grants: held, Lost: lost, Release: execenv.Release, Isolation: execenv.IsolationVM, Templates: h.templates.status()}
	h.pool.Fill(&report)
	return report, nil
}

// Ensure starts a microVM for a new grant or returns the existing occupancy.
func (h *Host) Ensure(ctx context.Context, spec execenv.Spec) (_ execenv.Env, resultErr error) {
	started := time.Now()
	defer func() { h.metrics.Admission(started, resultErr) }()
	if err := ctx.Err(); err != nil {
		return nil, execenv.Error("ensure", err)
	}
	if err := execenv.ValidateSpec(spec); err != nil {
		return nil, execenv.Error("ensure", err)
	}
	spec.Resources = h.pool.Resolve(spec.Resources)
	if spec.Resources.MemoryBytes%(1<<20) != 0 {
		return nil, execenv.Error("ensure", execenv.ErrInvalid)
	}
	spec.Labels = maps.Clone(spec.Labels)
	h.mu.Lock()
	if env, call, err := h.occupiedLocked(spec); env != nil || call != nil || err != nil {
		h.mu.Unlock()
		if call != nil {
			return waitEnsure(ctx, call)
		}
		if err != nil {
			return nil, execenv.Error("ensure", err)
		}
		return env.public, nil
	}
	record, ok := h.images[spec.Image]
	h.mu.Unlock()
	if err := h.probe(); err != nil {
		return nil, execenv.Error("ensure", err)
	}
	// Unverified or missing files are reported as unknown so callers
	// cannot tell a typo from a corrupt disk, and no host path leaks.
	if !ok {
		return nil, execenv.Error("ensure", execenv.ErrUnknownImage)
	}
	image, verified := record.verified()
	if !verified {
		return nil, execenv.Error("ensure", execenv.ErrUnknownImage)
	}
	h.mu.Lock()
	// Catalog verification happens without Host.mu. Recheck occupancy before
	// reserving because another caller may have completed in the meantime.
	if env, call, err := h.occupiedLocked(spec); env != nil || call != nil || err != nil {
		h.mu.Unlock()
		if call != nil {
			return waitEnsure(ctx, call)
		}
		if err != nil {
			return nil, execenv.Error("ensure", err)
		}
		return env.public, nil
	}
	if spec.Network == execenv.NetworkAllowlist && len(h.cfg.Allow) == 0 {
		h.mu.Unlock()
		return nil, execenv.Error("ensure", execenv.ErrNetwork)
	}
	seedDir := ""
	if spec.Seed != "" {
		if _, err := h.seeds.Get(spec.Seed); err != nil {
			h.mu.Unlock()
			return nil, execenv.Error("ensure", err)
		}
		seedDir = h.seeds.Dir(spec.Seed)
	}
	if err := h.pool.Reserve(spec.ID, spec.Resources); err != nil {
		h.mu.Unlock()
		return nil, execenv.Error("ensure", err)
	}
	launchCtx, cancel := context.WithCancel(ctx)
	ctl := control.New(spec.ID)
	call := &ensureCall{spec: spec, epoch: ctl.Epoch(), done: make(chan struct{}), cancel: cancel}
	h.pending[spec.ID] = call
	h.hub.Poke()
	treeDir := filepath.Join(h.cfg.WorkDir, "grants", string(spec.ID), workspaceName)
	dests := append([]string(nil), h.cfg.Allow...)
	h.mu.Unlock()
	ctl.Track(&h.metrics)
	ctl.OnChange(h.hub.Poke)
	env := &environment{
		gone:    make(chan struct{}),
		retired: make(chan struct{}),
		control: ctl,
		id:      spec.ID,
		spec:    spec,
		image:   image,
		host:    h,
		treeDir: treeDir,
		started: time.Now(),
	}
	env.ports.SetLimit(spec.Limits.PortBytes)
	env.public = env
	env.procs = procs.New(env.startProcess)
	grantDir := filepath.Dir(treeDir)
	if err := h.snapshots.createGrant(grantDir, spec.ID); err != nil {
		return h.completeEnsure(call, env, err)
	}
	call.ownsDir = true
	if err := os.MkdirAll(treeDir, 0o700); err != nil {
		return h.completeEnsure(call, env, err)
	}
	var att *netAttach
	if spec.Network == execenv.NetworkAllowlist {
		var err error
		att, err = h.setupNetwork(spec.ID, dests)
		env.attach = att
		if err != nil {
			return h.completeEnsure(call, env, err)
		}
	}
	// The epoch exists before the machine: the guest is started for it.
	req := startRequest{
		ID:        spec.ID,
		Kernel:    image.Kernel,
		Rootfs:    image.Rootfs,
		TreeDir:   treeDir,
		Disk:      filepath.Join(filepath.Dir(treeDir), diskName),
		Seed:      seedDir,
		Resources: spec.Resources,
		Limits:    spec.Limits,
		Attach:    att,
		Epoch:     ctl.Epoch(),
	}
	if tpl, ok := h.templates.pick(spec); ok {
		req.Restore = &restoreFrom{Dir: tpl.dir, Start: true}
	}
	inst, err := h.launch.Start(launchCtx, req)
	env.inst = inst
	if err != nil {
		return h.completeEnsure(call, env, err)
	}
	env.started = time.Now()
	if err := env.dial(launchCtx); err != nil {
		return h.completeEnsure(call, env, err)
	}
	receipt, _ := ctl.Peek()
	if err := env.persistReceipt(receipt); err != nil {
		return h.completeEnsure(call, env, err)
	}
	if err := os.Remove(filepath.Join(grantDir, incompleteName)); err != nil {
		return h.completeEnsure(call, env, err)
	}
	if err := syncPath(grantDir); err != nil {
		return h.completeEnsure(call, env, err)
	}
	ctl.SetPersistence(env.persistReceipt)
	if spec.WallTimeout > 0 || spec.IdleTimeout > 0 {
		env.timer = lifetime.New(func(r lifetime.Reason) { h.expire(env, r) })
		env.public = lifetime.Watch(env, env.timer)
	}
	return h.completeEnsure(call, env, nil)
}

// expire applies a grant's wall or idle timeout.
func (h *Host) expire(env *environment, r lifetime.Reason) {
	if r == lifetime.Wall {
		env.control.Expire()
		lifetime.Retire(env.retired, func(ctx context.Context) error { return h.expireExact(ctx, env, r) })
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = h.expireExact(ctx, env, r)
}

// Serialize the choice of cleanup with loss and explicit revoke. A timer
// can finish stopping a lost machine, but cannot acknowledge its loss.
func (h *Host) expireExact(ctx context.Context, env *environment, r lifetime.Reason) error {
	env.cleanup.Lock()
	defer env.cleanup.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if receipt, lost := env.control.Peek(); lost {
		h.mu.Lock()
		pending := h.grants[env.id] == env
		h.mu.Unlock()
		if !pending {
			return nil
		}
		err := h.cleanupLost(env, receipt)
		h.hub.Poke()
		return err
	}
	if r == lifetime.Wall {
		return h.revokeLocked(ctx, env, nil)
	}
	switch env.spec.IdleAction {
	case execenv.IdleFreeze:
		_, err := env.control.IdleWhen(ctx, env.timer.IdleDue, func(execenv.ControlReceipt) error { return env.freeze(ctx) })
		return err
	case execenv.IdleSuspend:
		suspend := func(done execenv.ControlReceipt) error { return env.suspend(ctx, done) }
		// A running grant is frozen and saved. One the caller froze is saved as it is.
		if ran, err := env.control.IdleWhen(ctx, env.timer.IdleDue, suspend); ran {
			return err
		}
		_, err := env.control.SuspendWhen(ctx, env.timer.IdleDue, suspend)
		return err
	default:
		return h.revokeLocked(ctx, env, env.timer.IdleDue)
	}
}

// occupiedLocked resolves an Ensure that needs no new machine: the grant is
// held (env), starting (call), lost, conflicting, or refused because the
// host is draining (err). All nil means the caller may start one.
func (h *Host) occupiedLocked(spec execenv.Spec) (*environment, *ensureCall, error) {
	if _, lost := h.lost[spec.ID]; lost {
		return nil, nil, execenv.ErrLost
	}
	if env, exists := h.grants[spec.ID]; exists {
		receipt, _ := env.control.Peek()
		env.mu.Lock()
		ended := env.revoked
		env.mu.Unlock()
		if ended || env.control.Expired() || receipt.State == execenv.ControlRevoked {
			return nil, nil, execenv.ErrRevoked
		}
		if !execenv.SameGrant(env.spec, spec) {
			return nil, nil, execenv.ErrConflict
		}
		return env, nil, nil
	}
	if call, exists := h.pending[spec.ID]; exists {
		if !execenv.SameGrant(call.spec, spec) {
			return nil, nil, execenv.ErrConflict
		}
		return nil, call, nil
	}
	if h.draining {
		return nil, nil, execenv.ErrDraining
	}
	return nil, nil, nil
}

func waitEnsure(ctx context.Context, call *ensureCall) (execenv.Env, error) {
	select {
	case <-ctx.Done():
		return nil, execenv.Error("ensure", ctx.Err())
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return call.env.public, nil
	}
}

func (h *Host) completeEnsure(call *ensureCall, env *environment, err error) (execenv.Env, error) {
	var cleanupErr error
	if err != nil {
		// Keep pending and its reservation through cleanup so a new Ensure
		// cannot start on the old attempt's directory.
		cleanupErr = env.revoke()
		if cleanupErr == nil && call.ownsDir {
			cleanupErr = os.RemoveAll(filepath.Dir(env.treeDir))
		}
		err = execenv.Error("ensure", errors.Join(err, cleanupErr))
	}
	env.mu.Lock()
	client := env.client
	env.mu.Unlock()
	h.mu.Lock()
	delete(h.pending, call.spec.ID)
	if err == nil || cleanupErr != nil {
		// A failed cleanup remains owned until Revoke can finish it.
		h.grants[call.spec.ID] = env
	} else {
		h.links.release(call.spec.ID)
		h.pool.Release(call.spec.ID)
	}
	if err == nil && env.timer != nil {
		env.timer.Start(env.spec.WallTimeout, env.spec.IdleTimeout)
	}
	call.env = env
	call.err = err
	call.cancel()
	close(call.done)
	h.mu.Unlock()
	h.hub.Poke()
	if err != nil {
		return nil, err
	}
	go env.watch()
	go env.watchLink(client)
	return env.public, nil
}

// LookupEpoch resolves an epoch-bound handle for the remote server.
func (h *Host) LookupEpoch(id execenv.ID, epoch string) (execenv.Env, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	env := h.grants[id]
	if env == nil {
		env = h.lost[id]
	}

	if env == nil {
		return nil, execenv.ErrRevoked
	}
	if env.Epoch() != epoch {
		return nil, execenv.ErrConflict
	}
	return env.public, nil
}

// Revoke stops the microVM and frees its resources.
func (h *Host) Revoke(ctx context.Context, id execenv.ID) error {
	if err := ctx.Err(); err != nil {
		return execenv.Error("revoke", err)
	}
	if err := execenv.ValidateGrantID(id); err != nil {
		return execenv.Error("revoke", err)
	}
	for {
		h.mu.Lock()
		call := h.pending[id]
		if call == nil {
			break
		}
		call.cancel()
		done := call.done
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return execenv.Error("revoke", ctx.Err())
		case <-done:
		}
	}
	env := h.grants[id]
	if env == nil {
		env = h.lost[id]
	}
	h.mu.Unlock()
	if env == nil {
		return nil
	}
	return h.revokeExact(ctx, env)
}

func (h *Host) revokeExact(ctx context.Context, env *environment) error {
	env.cleanup.Lock()
	defer env.cleanup.Unlock()
	return h.revokeLocked(ctx, env, nil)
}

// revokeLocked requires env.cleanup and may release the grant ID.
func (h *Host) revokeLocked(ctx context.Context, env *environment, eligible func() bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	active := h.grants[env.id] == env
	lost := h.lost[env.id] == env
	h.mu.Unlock()
	if !active && (!lost || eligible != nil) {
		return nil
	}
	if active {
		ran, err := env.control.RevokeWhen(ctx, eligible, func() error { return env.stop(execenv.ErrRevoked) })
		if err != nil || !ran {
			return execenv.Error("revoke", err)
		}
	}
	// The map entry still owns the directory and reservation throughout the
	// effect. No other retirement or replacement can touch this occupancy.
	if err := os.RemoveAll(filepath.Dir(statePath(h.cfg.WorkDir, env.id))); err != nil {
		return execenv.Error("revoke", err)
	}
	h.mu.Lock()
	delete(h.grants, env.id)
	delete(h.lost, env.id)
	env.timer.Stop()
	close(env.retired)
	if active {
		h.links.release(env.id)
		h.pool.Release(env.id)
	}
	h.mu.Unlock()
	h.hub.Poke()
	return nil
}

// lose releases an ended grant's resources and retains the lost epoch.
// A deadline or explicit revoke can retry unfinished cleanup.
func (h *Host) lose(env *environment, current func() bool) {
	env.cleanup.Lock()
	defer env.cleanup.Unlock()
	h.mu.Lock()
	active := h.grants[env.id] == env
	h.mu.Unlock()
	if !active {
		return
	}
	_, _ = env.control.Lose(context.Background(), current, func(receipt execenv.ControlReceipt) error {
		return h.cleanupLost(env, receipt)
	})
	h.hub.Poke()
}

// cleanupLost runs under env.cleanup, including on retries after a failed
// state write. Stop even if persistence fails and retain capacity until
// the receipt is durable and all machine resources are gone.
func (h *Host) cleanupLost(env *environment, receipt execenv.ControlReceipt) error {
	stateErr := env.persistState(receipt, true)
	stopErr := env.stop(execenv.ErrLost)
	err := errors.Join(stateErr, stopErr)
	if err == nil {
		err = clearLostGrant(h.cfg.WorkDir, env.id)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lost[env.id] != env {
		h.lostCount++
		h.lost[env.id] = env
	}
	if err == nil {
		env.timer.Stop()
		delete(h.grants, env.id)
		h.links.release(env.id)
		h.pool.Release(env.id)
	}
	return err
}
