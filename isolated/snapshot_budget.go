package isolated

import (
	"errors"
	"io/fs"
	"math"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sudosylabs/execenv"
)

const (
	defaultSnapshotBytes = 16 << 30
	// This space is left available for retiring or recovering existing
	// machines even when no further save or grant can be admitted.
	recoveryHeadroom = 16 << 20
	grantMetadata    = 1 << 20
	// In addition to a full dump of guest RAM, allow for the monitor's
	// device state and for the metadata needed to publish the pair.
	snapshotOverhead = 16 << 20
)

// snapshotBudget is independent of the public workspace reservation. Only
// monitor-owned files are inventoried. Count hard links once, including a
// restored pair kept alive solely by its load links inside a running jail.
type snapshotBudget struct {
	mu        sync.Mutex
	root      string
	limit     int64
	used      int64
	pending   int64
	available func(string) (int64, error)
}

func openSnapshotBudget(root string, limit int64) (*snapshotBudget, error) {
	if limit < 0 {
		return nil, execenv.ErrInvalid
	}
	if limit == 0 {
		limit = defaultSnapshotBytes
	}
	b := &snapshotBudget{root: root, limit: limit, available: snapshotAvailable}
	// A lowered limit can put the existing host over budget. Recovery and
	// cleanup must still be possible. Block new reservations until it fits.
	if err := b.inventory(); err != nil {
		return nil, err
	}
	return b, nil
}

// createGrant serializes the metadata reservation with publication of the
// directory used to reconstruct that charge after a restart.
func (b *snapshotBudget) createGrant(dir string, id execenv.ID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.check(grantMetadata); err != nil {
		return err
	}
	return createGrantDir(dir, id)
}

// stage reserves a whole new pair while all existing generations still
// count. Releasing an attempt relinquishes only its promise. Subsequent
// admissions recheck the disk, so failed cleanup never frees live bytes.
func (b *snapshotBudget) stage(memory int64, template bool) (func(), error) {
	extra := int64(snapshotOverhead)
	if template {
		extra += templateDiskBytes
	}
	if memory <= 0 || memory > math.MaxInt64-extra {
		return nil, execenv.ErrInvalid
	}
	need := memory + extra
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.check(need); err != nil {
		return nil, err
	}
	b.pending += need
	return sync.OnceFunc(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.pending -= need
	}), nil
}

func (b *snapshotBudget) check(need int64) error {
	if err := b.inventory(); err != nil {
		return err
	}
	available, err := b.available(b.root)
	if err != nil {
		return err
	}
	free := min(max(0, b.limit-b.used), available)
	free = max(0, free-recoveryHeadroom)
	free = max(0, free-b.pending)
	if need > free {
		return &execenv.CapacityError{Resource: execenv.ResourceDisk, Requested: need, Free: free}
	}
	return nil
}

// inventory runs at startup and under the admission lock. A file being
// replaced or removed is already covered by the active reservation.
func (b *snapshotBudget) inventory() error {
	seen := make(map[snapshotFileID]bool)
	var used int64
	charge := func(size int64) error {
		if size < 0 || size > math.MaxInt64-used {
			return execenv.ErrCapacity
		}
		used += size
		return nil
	}
	for _, category := range []string{"grants", "templates", jailsDir} {
		dir := filepath.Join(b.root, category)
		err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if name == dir {
				return nil
			}
			rel, err := filepath.Rel(dir, name)
			if err != nil {
				return err
			}
			parts := strings.Split(rel, string(filepath.Separator))
			switch category {
			case "grants":
				if len(parts) == 1 && entry.IsDir() {
					if err := charge(grantMetadata); err != nil {
						return err
					}
				}
				if len(parts) >= 2 && parts[1] != suspendedName && !strings.HasPrefix(parts[1], ".state-") {
					// The per-grant charge covers ordinary state and the
					// next replacement. Never walk a caller's workspace.
					if entry.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
			case jailsDir:
				// Only read the saved input pair and private output stages.
				if len(parts) >= 3 && parts[2] != "root" || len(parts) >= 4 && parts[3] != jailState && parts[3] != jailMemory && !strings.HasPrefix(parts[3], ".snapshot-") {
					if entry.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
			}
			if entry.IsDir() || !entry.Type().IsRegular() {
				return nil
			}
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if id, ok := fileIdentity(info); ok {
				if seen[id] {
					return nil
				}
				seen[id] = true
			}
			return charge(max(4096, info.Size()))
		})
		if err != nil {
			return err
		}
	}
	b.used = used
	return nil
}

type snapshotFileID struct{ dev, ino uint64 }
