package ctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/internal/hostplatform"
)

// Current is the only selection point. Stable executable and configuration
// paths pass through it from the first bootstrap.
func (o Options) releaseDir() string {
	return filepath.Join(o.Prefix, "lib", "execenv")
}

func (o Options) managedPrefix() string {
	target, err := os.Readlink(o.configPath())
	if err != nil || !filepath.IsAbs(target) {
		return ""
	}
	prefix := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(target))))
	if target != filepath.Join(prefix, "lib", "execenv", "current", hostConfigName) {
		return ""
	}
	return prefix
}

func (o Options) selected(which string) (string, error) {
	name, err := os.Readlink(filepath.Join(o.releaseDir(), which))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !hostplatform.ReleaseName(name) {
		return "", errors.New("invalid host release selector")
	}
	return name, nil
}

func (o Options) newRelease() (string, error) {
	root := o.releaseDir()
	if !filepath.IsAbs(root) {
		return "", errors.New("upgrade requires an absolute --prefix")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	for _, dir := range []string{o.Prefix, filepath.Dir(root)} {
		if err := hostplatform.SyncDir(dir); err != nil {
			return "", err
		}
	}
	dir, err := os.MkdirTemp(root, "release-")
	if err != nil {
		return "", err
	}
	if err := o.markDirectory(dir, ""); err != nil {
		return "", err
	}
	return dir, nil
}

func syncRelease(path string, doc daemon.Config) error {
	for _, name := range upgradeNames {
		path := filepath.Join(path, name)
		if err := requireLinuxAMD64(path); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	if err := os.Chmod(path, 0o755); err != nil {
		return err
	}
	if err := daemon.Save(filepath.Join(path, hostConfigName), doc); err != nil {
		return err
	}
	return hostplatform.SyncDir(filepath.Dir(path))
}

func (o Options) releasePaths() []string {
	return []string{o.execenvPath(), filepath.Join(o.binDir(), "execenvctl"), o.configPath()}
}

var errNoInstallation = errors.New("no installation found, run bootstrap first")

// A host may have binaries staged for bootstrap without any release yet.
// A dangling configuration or managed binary link is a broken installation.
func (o Options) hasReleaseLinks() bool {
	for _, path := range o.releasePaths() {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || path == o.configPath() {
			return true
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil || target == filepath.Join(o.releaseDir(), "current", filepath.Base(path)) {
				return true
			}
		}
	}
	return false
}

func (o Options) installedRelease() (string, error) {
	selector := filepath.Join(o.releaseDir(), "current")
	name, err := o.selected("current")
	if err == nil && name == "" && !o.hasReleaseLinks() {
		return "", errNoInstallation
	}
	if err != nil || name == "" {
		return "", fmt.Errorf("unsupported installation layout: expected %s to link to release-<number>", selector)
	}
	dir := filepath.Join(o.releaseDir(), name)
	if _, owned := o.ownedDirectory(dir); !owned {
		return "", fmt.Errorf("unsupported installation layout: expected %s to link to a managed release, cannot verify %s", selector, dir)
	}
	for _, path := range o.releasePaths() {
		want := filepath.Join(selector, filepath.Base(path))
		if target, err := os.Readlink(path); err != nil || target != want {
			return "", fmt.Errorf("unsupported installation layout: expected %s to link to %s", path, want)
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("unsupported installation layout: expected %s to link to a regular file at %s", path, want)
		}
	}
	return name, nil
}

func replaceLink(path, dest string) error {
	if old, err := os.Readlink(path); err == nil && old == dest {
		return nil
	}
	dir := filepath.Dir(path)
	tmp, err := os.MkdirTemp(dir, ".select-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(dest, link); err != nil {
		return err
	}
	if err := os.Rename(link, path); err != nil {
		return err
	}
	return hostplatform.SyncDir(dir)
}

func (o Options) boundary(step string) error {
	if o.afterPublish != nil {
		return o.afterPublish(step)
	}
	return nil
}

// selectRelease is idempotent on either side of every rename. The previous
// generation remains reachable before and after the single current swap.
func (m *maintenance) selectRelease() error {
	o := m.opts
	root := o.releaseDir()
	if !hostplatform.ReleaseName(m.Generation) || !hostplatform.ReleaseName(m.Previous) || m.Root != root {
		return errors.New("release intent does not match installation, verify --prefix")
	}
	current, err := o.installedRelease()
	if err != nil {
		return err
	}
	if current != m.Generation && current != m.Previous {
		return errors.New("active release changed during publication")
	}
	selected := filepath.Join(root, m.Generation)
	cfg, err := loadHost(filepath.Join(selected, hostConfigName))
	if err != nil {
		return err
	}
	for _, name := range upgradeNames {
		if err := requireLinuxAMD64(filepath.Join(selected, name)); err != nil {
			return err
		}
	}
	for _, img := range cfg.Images {
		if !catalogImageReady(img) {
			return errors.New("selected catalog is incomplete")
		}
	}
	if err := replaceLink(filepath.Join(root, "previous"), m.Previous); err != nil {
		return err
	}
	if err := o.boundary("previous"); err != nil {
		return err
	}
	if err := replaceLink(filepath.Join(root, "current"), m.Generation); err != nil {
		return err
	}
	return o.boundary("current")
}

func (m *maintenance) activate() error {
	o := m.opts
	if m.Generation != "" {
		// A service may have been started by a supervisor after the
		// manager died. Reacquire the recorded owner before replaying.
		if _, err := o.operate(daemon.OperatorStatus); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			reply, err := daemon.HoldAdmission(ctx, o.socketPath(), m.Owner)
			if err != nil {
				return err
			}
			if reply.State != daemon.DrainDrained || reply.Grants != 0 {
				return errGrantsLive
			}
			if o.unitActive() && !m.Restart {
				m.Restart = true
				if err := m.Save(o.configPath()); err != nil {
					return err
				}
			}
		} else if err := o.checkUpgrade(); err != nil {
			return err
		}
		if err := m.selectRelease(); err != nil {
			return err
		}
	}
	if err := m.restart(); err != nil {
		return fmt.Errorf("activation pending, rerun upgrade: %w", err)
	}
	if err := o.boundary("activated"); err != nil {
		return err
	}
	if err := m.finish(); err != nil {
		return err
	}
	_, err := o.reclaim()
	return err
}

func (m *maintenance) publish(next, previous string) error {
	m.Root = m.opts.releaseDir()
	m.Generation, m.Previous = next, previous
	m.Phase = hostplatform.Publishing
	if err := m.Save(m.opts.configPath()); err != nil {
		return err
	}
	if err := m.opts.boundary("intent"); err != nil {
		return err
	}
	return m.activate()
}

// Rollback reselects the retained host release, including its catalog,
// without downloading assets. A failed activation can be reversed directly.
func Rollback(opts Options, stdout io.Writer) (result error) {
	opts = opts.resolved()
	lock, err := opts.lockConfig()
	if err != nil {
		return err
	}
	defer lock.Close()
	record, err := hostplatform.ReadMaintenance(opts.configPath())
	if err != nil {
		return err
	}
	var m *maintenance
	previous, current := record.Previous, record.Generation
	if record.Owner != "" {
		if record.Phase != hostplatform.Publishing || previous == "" || record.Root != opts.releaseDir() {
			return errors.New("finish interrupted maintenance with upgrade first")
		}
		m = &maintenance{opts, record}
		if _, err := opts.operate(daemon.OperatorStatus); err != nil && !opts.unitActive() {
			// Respect an operator who stopped a failed service.
			m.Restart = false
		}

	} else {
		previous, err = opts.selected("previous")
		if err != nil {
			return err
		}
		current, err = opts.installedRelease()
		if err != nil {
			return err
		}
		if previous == "" {
			return errors.New("no previous release is retained")
		}
		m, _, err = opts.hold()
		if err != nil {
			return err
		}
		defer m.abort(&result)
	}
	if err := opts.checkUpgrade(); err != nil {
		return err
	}
	if err := m.publish(previous, current); err != nil {
		return err
	}
	if stdout != nil {
		fmt.Fprintln(stdout, "rollback=complete")
	}
	return nil
}
