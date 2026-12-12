package ctl

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/internal/hostplatform"
	"github.com/sudosylabs/execenv/isolated"
)

const ownershipFile = ".execenv-managed"

// Ownership is independent of the catalog entry. A failed transfer can be
// swept later, but a directory owned by another host is never a candidate.
func (o Options) markDirectory(dir, hash string) error {
	path, err := filepath.Abs(o.configPath())
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, ownershipFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(path + "\n" + hash); err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (o Options) ownedDirectory(dir string) (string, bool) {
	path, err := filepath.Abs(o.configPath())
	if err != nil {
		return "", false
	}
	data, err := os.ReadFile(filepath.Join(dir, ownershipFile))
	hash, ok := strings.CutPrefix(string(data), path+"\n")
	return hash, err == nil && ok
}

// A pre-migration catalog has no ownership file. Only a selected, verified
// pair in the old manager's exact layout is eligible for adoption.
func (o Options) adoptCatalog(doc daemon.Config) error {
	for _, img := range doc.Images {
		dir := filepath.Join(o.State, "images", img.Hash)
		if !isolated.ValidDigest(img.Hash) || img.Kernel != filepath.Join(dir, "kernel") || img.Rootfs != filepath.Join(dir, "rootfs") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, ownershipFile)); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 2 || !entries[0].Type().IsRegular() || !entries[1].Type().IsRegular() {
			continue
		}
		if got, err := isolated.Digest(img.Kernel, img.Rootfs); err != nil || got != img.Hash {
			continue
		}
		if err := o.markDirectory(dir, img.Hash); err != nil {
			return errors.New("cannot record ownership of previous catalog files")
		}
		if err := hostplatform.SyncDir(dir); err != nil {
			return errors.New("cannot sync previous catalog ownership")
		}
	}
	return nil
}

// grants (including suspended machines) refer to exact paths. Templates
// are identified by their source digest. Incomplete inventories defer all
// collection instead of guessing at references during a state transition.
type catalogPins struct {
	dirs   map[string]bool
	hashes map[string]bool
}

func (p catalogPins) add(kernel, rootfs string) {
	for _, path := range []string{kernel, rootfs} {
		if path == "" {
			continue
		}
		p.dirs[filepath.Dir(path)] = true
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			p.dirs[filepath.Dir(resolved)] = true
		}
	}
}

func (p catalogPins) inventory(doc daemon.Config) bool {
	for _, img := range doc.Images {
		p.add(img.Kernel, img.Rootfs)
	}
	if doc.WorkDir == "" {
		return false
	}
	for _, kind := range []string{"grants", "templates"} {
		base := filepath.Join(doc.WorkDir, kind)
		entries, err := os.ReadDir(base)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false
		}
		for _, ent := range entries {
			if !ent.IsDir() {
				return false
			}
			dir := filepath.Join(base, ent.Name())
			if kind == "grants" {
				raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
				var state struct {
					Boot struct{ Kernel, Rootfs, Hash string } `json:"boot_image"`
				}
				if err != nil || json.Unmarshal(raw, &state) != nil || !isolated.ValidDigest(state.Boot.Hash) {
					return false
				}
				p.add(state.Boot.Kernel, state.Boot.Rootfs)
				p.hashes[state.Boot.Hash] = true
			} else {
				raw, err := os.ReadFile(filepath.Join(dir, "template.json"))
				var meta struct{ Hash string }
				if err != nil || json.Unmarshal(raw, &meta) != nil || !isolated.ValidDigest(meta.Hash) {
					return false
				}
				p.hashes[meta.Hash] = true
			}
		}
	}
	return true
}

func (p catalogPins) pinned(dir, hash string) bool {
	if p.hashes[hash] || p.dirs[dir] {
		return true
	}
	resolved, err := filepath.EvalSymlinks(dir)
	return err == nil && p.dirs[resolved]
}

// reclaim runs with the manager lock and no pending activation. Both the
// current configuration and the retained release protect their inventories.
func (o Options) reclaim() (int, error) {
	if err := o.requireIdle(); err != nil {
		return 0, err
	}
	doc, err := loadHost(o.configPath())
	if err != nil {
		return 0, err
	}
	if err := o.adoptCatalog(doc); err != nil {
		return 0, err
	}
	pins := catalogPins{map[string]bool{}, map[string]bool{}}
	if !pins.inventory(doc) {
		return 0, nil
	}
	current, err := o.selected("current")
	if err != nil {
		return 0, err
	}
	previous, err := o.selected("previous")
	if err != nil {
		return 0, err
	}
	if previous != "" {
		rollback, err := loadHost(filepath.Join(o.releaseDir(), previous, hostConfigName))
		if err != nil {
			return 0, err
		}
		if !pins.inventory(rollback) {
			return 0, nil
		}
	}
	count := 0
	for _, base := range []string{o.releaseDir(), filepath.Join(o.State, "images")} {
		entries, err := os.ReadDir(base)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return count, err
		}
		for _, ent := range entries {
			name := ent.Name()
			if !ent.IsDir() || name == current || name == previous {
				continue
			}
			dir := filepath.Join(base, name)
			hash, owned := o.ownedDirectory(dir)
			if !owned {
				continue
			}
			if base == o.releaseDir() {
				if !hostplatform.ReleaseName(name) || hash != "" {
					continue
				}
			} else if !isolated.ValidDigest(hash) || pins.pinned(dir, hash) || name != hash && !strings.HasPrefix(name, ".catalog-") {
				continue
			}
			if err := os.RemoveAll(dir); err != nil {
				return count, errors.New("cannot reclaim an obsolete managed directory")
			}
			count++
		}
		if err := hostplatform.SyncDir(base); err != nil {
			return count, err
		}
	}
	return count, nil
}

// Collect reclaims unused managed host files after saved grants end or a
// staging attempt is interrupted. Pending releases must be recovered first.
func Collect(opts Options, out io.Writer) error {
	opts = opts.resolved()
	lock, err := opts.lockConfig()
	if err != nil {
		return err
	}
	defer lock.Close()
	n, err := opts.reclaim()
	if err == nil && out != nil {
		fmt.Fprintf(out, "reclaimed_directories=%d\n", n)
	}
	return wrap("gc", err)
}
