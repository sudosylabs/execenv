package isolated

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/start"
)

// startTimeout bounds how long a booted or restored guest may take to
// reach its start message.
const startTimeout = 60 * time.Second

// templateDiskBytes is the placeholder disk a template is built with. The
// guest never mounts it: init waits for a start before it touches a disk,
// and each grant's own disk takes its place.
const templateDiskBytes = 64 << 20

// restoreFrom is a saved machine a grant starts from instead of booting.
type restoreFrom struct {
	// Dir holds the saved state and memory.
	Dir string
	// Start says the guest waits for a start message: true for a
	// template, false for a suspended grant, which carries on where it
	// stopped.
	Start bool
	// Own hands the files to the grant's jail identity: a suspended
	// grant's are its own, a template's are shared and read only.
	Own bool
}

// placeSaved links a saved machine's files into the jail root, where the
// monitor loads them.
func (j jailLayout) placeSaved(r *restoreFrom) error {
	for _, name := range []string{jailState, jailMemory} {
		dst := j.host(name)
		if err := os.Link(filepath.Join(r.Dir, name), dst); err != nil {
			return err
		}
		if r.Own {
			if err := os.Chown(dst, j.uid, j.gid); err != nil {
				return err
			}
		}
	}
	return nil
}

// bring makes a started machine a running guest: a restored one is loaded,
// shown its own disk and resumed; then a guest that waits for a start is
// given one.
func (l *processLauncher) bring(ctx context.Context, req startRequest, p *processInstance) error {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	if req.Restore != nil {
		if err := waitSocket(ctx, p.api); err != nil {
			return err
		}
		m := newMonitor(p.api)
		defer m.close()
		dev := ""
		if req.Attach != nil {
			dev = req.Attach.Dev
		}
		if err := m.load(ctx, dev); err != nil {
			return err
		}
		if err := m.rescanDisk(ctx); err != nil {
			return err
		}
		// The saved machine had its own limits, or none: these are the
		// grant's.
		if err := p.UpdateLimits(ctx, req.Limits, req.Attach != nil); err != nil {
			return err
		}
		if err := m.resumeMachine(ctx); err != nil {
			return err
		}
	}
	if req.Epoch == "" || (req.Restore != nil && !req.Restore.Start) {
		return nil
	}
	msg, err := start.New(req.Epoch, startNet(req.Attach))
	if err != nil {
		return err
	}
	return untilDone(ctx, func() error {
		conn, err := dialGuest(ctx, p.sock, start.Port)
		if err != nil {
			return err
		}
		defer conn.Close()
		return guestHandshake(ctx, conn, func() error { return start.Send(conn, msg) })
	})
}

// startNet is the network a guest is started with: its link's addresses.
func startNet(a *netAttach) *start.Net {
	if a == nil {
		return nil
	}
	return &start.Net{Address: a.GuestIP, Prefix: a.Prefix, Gateway: a.HostIP}
}

// untilDone retries fn until it succeeds or ctx ends: the guest is not
// listening the moment its machine starts.
func untilDone(ctx context.Context, fn func() error) error {
	for {
		err := fn()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(execenv.ErrUnavailable, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Save writes the running machine's state and memory into dir, mode 0600,
// leaving the machine paused. The grant's agent link breaks with it.
func (p *processInstance) Save(ctx context.Context, dir string) error {
	// A signal-stopped monitor cannot answer its API.
	m := newMonitor(p.api)
	defer m.close()
	recontain := func(cause error) error {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// If PAUSE was accepted before an interrupted response, restore the
		// API's running state before reapplying the original signal pause.
		resumeErr := m.resumeMachine(cleanup)
		return errors.Join(cause, resumeErr, p.Pause(cleanup))
	}
	if err := p.Resume(ctx); err != nil {
		return errors.Join(err, p.Pause(context.WithoutCancel(ctx)))
	}
	if err := m.pauseMachine(ctx); err != nil {
		return recontain(err)
	}
	if err := p.savePair(ctx, m, dir, 0o600); err != nil {
		return recontain(err)
	}
	return nil
}

// savePair publishes both files with one rename. The input pair may still
// back a private memory map and must never be opened for writes.
func (p *processInstance) savePair(ctx context.Context, m *monitor, dir string, mode os.FileMode) error {
	root := filepath.Join(p.rec.Jail, "root")
	stage, err := os.MkdirTemp(root, ".snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := os.Chown(stage, p.rec.UID, -1); err != nil {
		return err
	}
	name := filepath.Base(stage)
	if err := m.save(ctx, filepath.Join(name, jailState), filepath.Join(name, jailMemory)); err != nil {
		return err
	}
	for _, name := range []string{jailState, jailMemory} {
		dst := filepath.Join(stage, name)
		if err := os.Chown(dst, 0, 0); err != nil {
			return err
		}
		if err := os.Chmod(dst, mode); err != nil {
			return err
		}
		if err := syncPath(dst); err != nil {
			return err
		}
	}
	if err := os.Chown(stage, 0, 0); err != nil {
		return err
	}
	if err := syncPath(stage); err != nil {
		return err
	}
	if err := replaceSnapshot(stage, dir); err != nil {
		return err
	}
	return syncPath(filepath.Dir(dir))
}

// templateMeta names what a template was built from. A template whose
// image or shape no longer matches is built again.
type templateMeta struct {
	Image string `json:"image"`
	Hash  string `json:"hash"`
	Shape Shape  `json:"shape"`
	// Net is set for a template saved with a network device.
	Net bool `json:"net,omitempty"`
}

const templateMetaName = "template.json"

// buildTemplate boots image as shape with a placeholder disk, and with
// network device att when it is set, waits until its guest is idle,
// waiting for a start, then saves it into dir. The guest has no address
// yet: each grant's start gives it its own, and its restore its own
// device. Files are shared by every grant restored from it, so they are
// root's and read only.
func (l *processLauncher) buildTemplate(ctx context.Context, image Image, shape Shape, att *netAttach, dir string) (retry func(context.Context) error, result error) {
	work := dir + ".build"
	if err := os.RemoveAll(work); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	req := startRequest{
		ID:        (templateKey{image.ID, shape.Name, att != nil}).identity(),
		Kernel:    image.Kernel,
		Rootfs:    image.Rootfs,
		TreeDir:   filepath.Join(work, workspaceName),
		Disk:      filepath.Join(work, diskName),
		Resources: execenv.Resources{CPUMillis: int64(shape.VCPUs) * 1000, MemoryBytes: shape.MemoryBytes, DiskBytes: templateDiskBytes},
		Attach:    att,
	}
	inst, err := l.Start(ctx, req)
	cleanup := func(stopCtx context.Context) error {
		if inst != nil {
			if err := inst.Stop(stopCtx); err != nil {
				return err
			}
			inst = nil
		}
		return os.RemoveAll(work)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := cleanup(stopCtx); err != nil {
			retry, result = cleanup, errors.Join(result, err)
		}
	}()
	if err != nil {
		return nil, err
	}
	p := inst.(*processInstance)
	wait, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	if err := untilDone(wait, func() error {
		conn, err := dialGuest(wait, p.sock, start.Port)
		if err != nil {
			return err
		}
		defer conn.Close()
		return guestHandshake(wait, conn, func() error { return start.Probe(conn) })
	}); err != nil {
		return nil, err
	}
	m := newMonitor(p.api)
	defer m.close()
	if err := m.pauseMachine(ctx); err != nil {
		return nil, err
	}
	saved := filepath.Join(work, "saved")
	if err := p.savePair(ctx, m, saved, 0o644); err != nil {
		return nil, err
	}
	meta, err := json.Marshal(templateMeta{Image: string(image.ID), Hash: image.Hash, Shape: shape, Net: att != nil})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(saved, templateMetaName), meta, 0o644); err != nil {
		return nil, err
	}
	stopCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	err = inst.Stop(stopCtx)
	stop()
	if err != nil {
		// Transfer the entire unfinished cleanup to the template owner.
		cleanupForRetry := cleanup
		cleanup = func(context.Context) error { return nil }
		return cleanupForRetry, err
	}
	inst = nil
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	return nil, os.Rename(saved, dir)
}

// readTemplate reports whether dir holds a template of image and shape,
// saved with a network device when net is set.
func readTemplate(dir string, image Image, shape Shape, net bool) bool {
	raw, err := os.ReadFile(filepath.Join(dir, templateMetaName))
	if err != nil {
		return false
	}
	var meta templateMeta
	if json.Unmarshal(raw, &meta) != nil {
		return false
	}
	if meta.Image != string(image.ID) || meta.Hash != image.Hash || meta.Shape != shape || meta.Net != net {
		return false
	}
	for _, name := range []string{jailState, jailMemory} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}
