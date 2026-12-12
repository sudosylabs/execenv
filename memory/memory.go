// Package memory is an in-process execenv host for tests and local development.
package memory

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/capacity"
	"github.com/sudosylabs/execenv/internal/content"
	"github.com/sudosylabs/execenv/internal/control"
	"github.com/sudosylabs/execenv/internal/files"
	"github.com/sudosylabs/execenv/internal/grants"
	"github.com/sudosylabs/execenv/internal/hoststats"
	"github.com/sudosylabs/execenv/internal/journal"
	"github.com/sudosylabs/execenv/internal/lifetime"
	"github.com/sudosylabs/execenv/internal/portconn"
	"github.com/sudosylabs/execenv/internal/procs"
	"github.com/sudosylabs/execenv/internal/seed"
)

var (
	_ execenv.Host = (*Host)(nil)
	_ execenv.Env  = (*environment)(nil)
)

// DefaultCapacity is a Config's capacity when it sets none: room for four
// grants of execenv.DefaultGrant.
var DefaultCapacity = execenv.DefaultGrant.Times(4)

// Config constructs an in-memory host.
type Config struct {
	Images []execenv.Image
	// Capacity is the host's totals, Defaults what a Spec's zero Resources
	// fields mean, and GrantMax the most one grant may ask for. Zero values
	// use DefaultCapacity, execenv.DefaultGrant and Capacity.
	Capacity execenv.Resources
	Defaults execenv.Resources
	GrantMax execenv.Resources
	Unusable bool
	// WorkDir holds each grant's workspace directory. Empty uses the
	// system's temporary directory.
	WorkDir string
}

// Host is an in-process execenv.Host. It is not isolated.
type Host struct {
	metrics  hoststats.Counters
	mu       sync.Mutex
	images   []execenv.Image
	pool     *capacity.Pool
	unusable bool
	workDir  string
	owned    bool
	closed   bool
	closeMu  sync.Mutex
	seedOps  sync.WaitGroup
	seeds    *seed.Store
	grants   map[execenv.ID]*environment
	// lost holds grants whose environment ended without a revoke until the
	// caller revokes them.
	lost      map[execenv.ID]*environment
	lostCount int
	draining  bool
	// hub follows the grants for the grant calls and watches.
	hub *grants.Hub
}

type environment struct {
	stats     hoststats.Grant
	ports     portconn.Set
	listeners map[netip.AddrPort]portListener

	control *control.State
	mu      sync.Mutex
	id      execenv.ID
	spec    execenv.Spec
	host    *Host
	frozen  bool
	// suspended models a saved machine: the grant is frozen and only its
	// disk is reserved until its caller thaws it.
	suspended bool
	revoked   bool
	lost      bool
	started   time.Time
	procs     *procs.Manager
	processes *processLog
	timer     *lifetime.Timer
	// public is what callers hold: the environment, watched for activity.
	public  execenv.Env
	retired chan struct{}
	// workspace is the grant's directory; journal projects into it.
	// journalMu serializes journal calls; guestMu is the simulated guest,
	// held by every guest write and by the journal's barrier.
	grantDir  string
	workspace string
	journal   *journal.Journal
	dirty     *dirty
	files     *files.FS
	journalMu sync.Mutex
	guestMu   sync.Mutex
}

// New returns an inert in-memory host.
func New(cfg Config) (*Host, error) {
	total := cfg.Capacity
	if total == (execenv.Resources{}) {
		total = DefaultCapacity
	}
	pool, err := capacity.New(total, cfg.Defaults, cfg.GrantMax)
	if err != nil {
		return nil, execenv.Error("memory", err)
	}
	owned := cfg.WorkDir == ""
	if owned {
		if cfg.WorkDir, err = os.MkdirTemp("", "execenv-memory-"); err != nil {
			return nil, execenv.Error("memory", err)
		}
	}
	seeds, err := seed.Open(filepath.Join(cfg.WorkDir, "seeds"), seed.Budget{})
	if err != nil {
		if owned {
			_ = os.RemoveAll(cfg.WorkDir)
		}
		return nil, execenv.Error("memory", err)
	}
	h := &Host{
		images:   append([]execenv.Image(nil), cfg.Images...),
		pool:     pool,
		unusable: cfg.Unusable,
		workDir:  cfg.WorkDir, owned: owned,
		seeds:  seeds,
		grants: make(map[execenv.ID]*environment),
		lost:   make(map[execenv.ID]*environment),
	}
	h.hub = grants.New(h.grantSnapshot)
	return h, nil
}

// Capabilities reports adapter-kind facts.
func (h *Host) Capabilities() execenv.Capabilities {
	return execenv.Capabilities{Isolated: false}
}

// SetDraining starts or stops draining. A draining host keeps serving the
// grants it holds, including Ensure of one of them, refuses new grants with
// execenv.ErrDraining, and reports Usable false with
// execenv.ReasonDraining. It is operator control, not part of the
// execenv.Host contract.
func (h *Host) SetDraining(on bool) {
	h.mu.Lock()
	h.draining = on
	h.mu.Unlock()
}

// ImagesInUse are the images live grants were started from.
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
	return out
}

// DurableGrants is false: the in-memory host's grants end with its process.
func (h *Host) DurableGrants() bool { return false }

// Lose ends a grant's environment as if its machine had died, without a
// revoke: its resources are freed and every call on the occupancy fails
// with execenv.ErrLost until the grant is revoked. It reports whether a live
// grant was lost. It is a test hook; nothing else loses an in-memory grant.
func (h *Host) Lose(id execenv.ID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	env := h.grants[id]
	if env == nil {
		return false
	}
	lost, _ := env.control.Lose(context.Background(), nil, func(execenv.ControlReceipt) error { return env.stop(execenv.ErrLost) })
	if !lost {
		return false
	}
	h.lostCount++
	h.lost[id] = env
	delete(h.grants, id)
	h.hub.Poke()
	h.pool.Release(id)
	return true
}

// Ready reports configured images and free capacity.
func (h *Host) Ready(ctx context.Context) (execenv.Report, error) {
	if err := ctx.Err(); err != nil {
		return execenv.Report{}, execenv.Error("ready", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	usable, reason := !h.unusable && !h.closed, ""
	switch {
	case !usable:
		reason = execenv.ReasonUnavailable
	case h.draining:
		usable, reason = false, execenv.ReasonDraining
	}
	stats := h.metrics.Snapshot()
	for _, e := range h.grants {
		r, _ := e.control.Peek()
		e.stats.AddTo(&stats, r)
	}
	report := execenv.Report{Operations: stats,
		Usable:    usable,
		Reason:    reason,
		Grants:    len(h.grants),
		Lost:      h.lostCount,
		Images:    append([]execenv.Image(nil), h.images...),
		Networks:  []execenv.Network{execenv.NetworkNone, execenv.NetworkAllowlist},
		Release:   execenv.Release,
		Isolation: execenv.IsolationNone,
	}
	h.pool.Fill(&report)
	return report, nil
}

// Ensure creates or returns the grant named by spec.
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
	spec.Labels = maps.Clone(spec.Labels)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, execenv.Error("ensure", execenv.ErrClosed)
	}
	if h.unusable {
		return nil, execenv.Error("ensure", execenv.ErrUnavailable)
	}
	if _, lost := h.lost[spec.ID]; lost {
		return nil, execenv.Error("ensure", execenv.ErrLost)
	}
	if env, ok := h.grants[spec.ID]; ok {
		if env.control.Expired() {
			return nil, execenv.ErrRevoked
		}
		if !execenv.SameGrant(env.spec, spec) {
			return nil, execenv.Error("ensure", execenv.ErrConflict)
		}
		return env.public, nil
	}
	if h.draining {
		return nil, execenv.Error("ensure", execenv.ErrDraining)
	}
	if !h.hasImage(spec.Image) {
		return nil, execenv.Error("ensure", execenv.ErrUnknownImage)
	}
	if spec.Seed != "" {
		if _, err := h.seeds.Get(spec.Seed); err != nil {
			return nil, execenv.Error("ensure", err)
		}
	}
	if err := h.pool.Reserve(spec.ID, spec.Resources); err != nil {
		return nil, execenv.Error("ensure", err)
	}
	grantDir, err := os.MkdirTemp(h.workDir, "execenv-grant-")
	if err != nil {
		h.pool.Release(spec.ID)
		return nil, execenv.Error("ensure", execenv.ErrUnavailable)
	}
	workspace := filepath.Join(grantDir, "workspace")
	store, err := content.Open(filepath.Join(grantDir, "content"))
	if err == nil {
		err = os.Mkdir(workspace, 0o755)
	}
	if err == nil && spec.Seed != "" {
		err = h.plant(spec.Seed, workspace)
	}
	if err != nil {
		_ = os.RemoveAll(grantDir)
		h.pool.Release(spec.ID)
		return nil, execenv.Error("ensure", execenv.ErrUnavailable)
	}
	env := &environment{
		retired:   make(chan struct{}),
		control:   control.New(spec.ID),
		id:        spec.ID,
		spec:      spec,
		started:   time.Now(),
		host:      h,
		processes: newProcessLog(),
		grantDir:  grantDir,
		workspace: workspace,
		dirty:     newDirty(),
	}
	env.ports.SetLimit(spec.Limits.PortBytes)
	env.journal = journal.New(workspace, store, lockBarrier{&env.guestMu}, nil)
	env.dirty.touch()
	env.journal.Watch(env.dirty)
	if env.files, err = files.New(workspace, filepath.Join(grantDir, "staging")); err != nil {
		env.journal.Close()
		_ = os.RemoveAll(grantDir)
		h.pool.Release(spec.ID)
		return nil, execenv.Error("ensure", execenv.ErrUnavailable)
	}
	env.journal.ShareFiles(env.files)
	// The in-memory processes are a stand-in shell, not processes; they run
	// above the same process manager every adapter shares.
	env.procs = procs.New(env.startProcess)
	env.public = env
	env.control.Track(&h.metrics)
	if spec.WallTimeout > 0 || spec.IdleTimeout > 0 {
		env.timer = lifetime.New(func(r lifetime.Reason) { h.expire(env, r) })
		env.public = lifetime.Watch(env, env.timer)
		env.timer.Start(spec.WallTimeout, spec.IdleTimeout)
	}
	env.control.OnChange(h.hub.Poke)
	h.grants[spec.ID] = env
	h.hub.Poke()
	return env.public, nil
}

// expire applies a grant's wall or idle timeout.
func (h *Host) expire(env *environment, r lifetime.Reason) {
	if r == lifetime.Wall {
		env.control.Expire()
		lifetime.Retire(env.retired, func(ctx context.Context) error { return h.revokeExact(ctx, env) })
		return
	}
	ctx := context.Background()
	if r == lifetime.Idle && env.spec.IdleAction == execenv.IdleFreeze {
		_, _ = env.control.IdleWhen(ctx, env.timer.IdleDue, func(execenv.ControlReceipt) error { return env.freeze(ctx) })
		return
	}
	if r == lifetime.Idle && env.spec.IdleAction == execenv.IdleSuspend {
		suspend := func(execenv.ControlReceipt) error { return env.suspend(ctx) }
		// A running grant is frozen and suspended; one the caller froze is
		// suspended as it is.
		if ran, _ := env.control.IdleWhen(ctx, env.timer.IdleDue, suspend); !ran {
			_, _ = env.control.SuspendWhen(ctx, env.timer.IdleDue, suspend)
		}
		return
	}
	_ = h.revokeExactWhen(ctx, env, env.timer.IdleDue)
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

// Revoke destroys the grant if it exists.
func (h *Host) Revoke(ctx context.Context, id execenv.ID) error {
	if err := ctx.Err(); err != nil {
		return execenv.Error("revoke", err)
	}
	if err := execenv.ValidateGrantID(id); err != nil {
		return execenv.Error("revoke", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if lost := h.lost[id]; lost != nil {
		delete(h.lost, id)
		close(lost.retired)
	}
	h.hub.Poke()
	env := h.grants[id]
	if env == nil {
		return nil
	}
	if err := env.revoke(); err != nil {
		return err
	}
	delete(h.grants, id)
	env.timer.Stop()
	close(env.retired)
	h.hub.Poke()
	h.pool.Release(id)
	return nil
}

func (h *Host) revokeExact(ctx context.Context, env *environment) error {
	return h.revokeExactWhen(ctx, env, nil)
}

func (h *Host) revokeExactWhen(ctx context.Context, env *environment, eligible func() bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lost[env.id] == env {
		if eligible != nil {
			return nil
		}
		delete(h.lost, env.id)
		env.timer.Stop()
		close(env.retired)
		h.hub.Poke()
	}
	if h.grants[env.id] != env {
		return nil
	}
	ran, err := env.control.RevokeWhen(ctx, eligible, func() error { return env.stop(execenv.ErrRevoked) })
	if err != nil {
		return err
	}
	if !ran {
		return nil
	}
	delete(h.grants, env.id)
	env.timer.Stop()
	close(env.retired)
	h.hub.Poke()
	h.pool.Release(env.id)
	return nil
}

func (h *Host) hasImage(want execenv.Image) bool {
	return slices.Contains(h.images, want)
}

func (e *environment) ID() execenv.ID { return e.id }

// UpdateLimits records the limits. The in-memory host has no devices to
// throttle.
func (e *environment) UpdateLimits(ctx context.Context, fence execenv.ProjectionFence, limits execenv.Limits) error {
	if err := execenv.ValidateLimits(limits); err != nil {
		return execenv.Error("update_limits", err)
	}
	return e.control.Run(ctx, fence, func() error {
		e.ports.SetLimit(limits.PortBytes)
		return nil
	})
}

func (e *environment) freeze(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return execenv.Error("freeze", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.revoked {
		return e.guard("freeze")
	}
	e.frozen = true
	e.procs.Freeze()
	e.ports.End(execenv.ErrFrozen)
	return nil
}

// suspend freezes the grant, or keeps it frozen, and releases its CPU and
// memory as a saved machine would; only its disk stays reserved. Its
// processes keep their state, frozen.
func (e *environment) suspend(ctx context.Context) error {
	if err := e.freeze(ctx); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.suspended || e.revoked {
		return nil
	}
	if err := e.host.pool.Replace(e.id, execenv.Resources{DiskBytes: e.spec.Resources.DiskBytes}); err != nil {
		return err
	}
	e.suspended = true
	return nil
}

func (e *environment) thaw(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return execenv.Error("thaw", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.revoked {
		return e.guard("thaw")
	}
	if e.suspended {
		// Resuming needs the grant's CPU and memory again: until they fit
		// it stays suspended.
		if err := e.host.pool.Replace(e.id, e.spec.Resources); err != nil {
			return execenv.Error("thaw", err)
		}
		e.suspended = false
	}
	e.frozen = false
	e.procs.Thaw()
	return nil
}

func (e *environment) Retired() <-chan struct{} { return e.retired }

func (e *environment) Revoke(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return execenv.Error("revoke", err)
	}
	return e.host.revokeExact(ctx, e)
}

func (e *environment) revoke() error {
	return e.control.Revoke(context.Background(), func() error { return e.stop(execenv.ErrRevoked) })
}

// stop ends the environment for cause, ErrRevoked or ErrLost.
func (e *environment) stop(cause error) (resultErr error) {
	started := time.Now()
	defer func() { e.host.metrics.Cleanup(&e.stats, started, resultErr) }()
	// A failed user revoke must leave the wall deadline armed through
	// cleanup and receipt persistence. A lost epoch awaits explicit release.
	if errors.Is(cause, execenv.ErrLost) {
		e.timer.Stop()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.revoked = true
	e.lost = errors.Is(cause, execenv.ErrLost) || e.lost
	e.frozen = false
	e.procs.End(cause)
	e.ports.End(cause)
	e.listeners = nil
	e.journalMu.Lock()
	e.journal.Close()
	e.journalMu.Unlock()
	return os.RemoveAll(e.grantDir)
}

// Close refuses new work, retires every grant and removes automatically
// allocated storage. An explicit WorkDir and its seeds belong to the caller.
// It is safe to repeat Close, including after a cleanup error.
func (h *Host) Close() error {
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	h.mu.Lock()
	h.closed = true
	envs := make([]*environment, 0, len(h.grants)+len(h.lost))
	for _, e := range h.grants {
		envs = append(envs, e)
	}
	for _, e := range h.lost {
		envs = append(envs, e)
	}
	h.mu.Unlock()
	var result error
	for _, e := range envs {
		result = errors.Join(result, h.revokeExact(context.Background(), e))
	}
	h.seedOps.Wait()
	if result == nil && h.owned {
		result = os.RemoveAll(h.workDir)
		if result == nil {
			h.owned = false
		}
	}
	return result
}

func (h *Host) beginSeed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.seedOps.Add(1)
	return true
}
