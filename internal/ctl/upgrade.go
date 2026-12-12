package ctl

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/internal/hostplatform"
	"github.com/sudosylabs/execenv/isolated"
)

var upgradeNames = []string{execenvName, "execenvctl"}

// Upgrade replaces execenvctl and execenv from this process's tagged
// release, reinstalls every catalog id already on the host so the baked
// agent matches, then restarts a running daemon once. The host token and
// TLS files are not touched. An upgrade requires an empty host because
// releases can change the guest protocol or the boot artifacts.
func Upgrade(opts Options, stdout io.Writer) (result error) {
	opts = opts.resolved()
	lock, err := opts.lockConfig()
	if err != nil {
		return wrap("upgrade", fmt.Errorf("lock host configuration: %w", err))
	}
	defer lock.Close()
	if recovered, err := opts.recoverMaintenance(); err != nil || recovered {
		if err == nil && stdout != nil {
			fmt.Fprintln(stdout, "upgraded=recovered")
		}
		return wrap("upgrade", err)
	}
	if err := opts.requireIdle(); err != nil {
		return err
	}
	if err := opts.checkUpgrade(); err != nil {
		return wrap("upgrade", err)
	}
	if err := os.MkdirAll(opts.binDir(), 0o755); err != nil {
		return wrap("upgrade", err)
	}
	base, err := opts.releaseBase()
	if err != nil {
		return err
	}
	sums, err := opts.fetchChecksums(base)
	if err != nil {
		return err
	}
	idx, err := opts.fetchIndex(base, sums)
	if err != nil {
		return err
	}
	doc, err := loadHost(opts.configPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	opts.catalogBytes = doc.CatalogBytes
	if doc.OperatorSocket != "" {
		if _, err := opts.reclaim(); err != nil {
			return err
		}
	}
	for _, image := range doc.Images {
		if _, err := idx.lookup(image.ID); err != nil {
			return wrap("upgrade", fmt.Errorf("installed image %s missing from this release", image.ID))
		}
	}
	stage, err := opts.newRelease()
	if err != nil {
		return wrap("upgrade", err)
	}
	keepStage := false
	defer func() {
		if !keepStage {
			_ = os.RemoveAll(stage)
		}
	}()
	var need []stagedFile
	for _, name := range upgradeNames {
		want, ok := sums[name]
		if !ok {
			return wrap("upgrade", fmt.Errorf("%s missing from %s", name, checksumName))
		}
		dest := filepath.Join(opts.binDir(), name)
		if fileMatches(dest, want) && executable(dest) {
			if err := installFile(dest, filepath.Join(stage, name), 0o755); err != nil {
				return err
			}
			if err := verifyChecksum(filepath.Join(stage, name), want); err != nil {
				return err
			}
			continue
		}
		need = append(need, stagedFile{name: name, dest: dest, tmp: filepath.Join(stage, name), want: want})
	}
	for _, item := range need {
		if err := stageReleaseBinary(base, item); err != nil {
			return err
		}
	}
	runtimeChanged := false
	if doc.Runtime != "" || doc.Supervisor != "" {
		pair, err := opts.prepareRuntime(doc.Runtime, doc.Supervisor)
		if err != nil {
			return err
		}
		runtimeChanged = pair.runtime != doc.Runtime || pair.supervisor != doc.Supervisor
		doc.Runtime, doc.Supervisor = pair.runtime, pair.supervisor
	}

	var images []string
	for i, current := range doc.Images {
		entry, _ := idx.lookup(current.ID)
		if current.Hash == entry.Hash {
			if catalogImageReady(current) {
				if err := entry.verifyAssets(current.Kernel, current.Rootfs); err != nil {
					return err
				}
				continue
			}
		}
		next, err := prepareCatalogImage(opts, base, idx.Kernel, entry, doc.Images)
		if err != nil {
			return err
		}
		doc.Images[i] = next
		images = append(images, entry.ID)
	}
	legacy := filepath.Join(opts.binDir(), ".execenv-restart-pending")
	current, err := opts.selected("current")
	if err != nil {
		return err
	}
	if current != "" && len(need) == 0 && len(images) == 0 && !runtimeChanged && !fileExists(legacy) {
		if stdout != nil {
			fmt.Fprintln(stdout, "upgraded=already current")
		}
		return nil
	}
	if doc.OperatorSocket == "" {
		return wrap("upgrade", errors.New("rerun bootstrap to configure the operator socket"))
	}
	if err := syncRelease(stage, doc); err != nil {
		return err
	}
	m, _, err := opts.hold()
	if err != nil {
		return wrap("upgrade", err)
	}
	defer m.abort(&result)
	if err := opts.checkUpgrade(); err != nil {
		return wrap("upgrade", err)
	}
	previous, err := opts.priorRelease(stage)
	if err != nil {
		return wrap("upgrade", err)
	}
	keepStage = true
	if err := m.publish(filepath.Base(stage), previous); err != nil {
		return wrap("upgrade", err)
	}
	if stdout != nil {
		var replaced []string
		for _, item := range need {
			replaced = append(replaced, item.name)
		}
		if runtimeChanged {
			replaced = append(replaced, "runtime")
		}
		if len(replaced)+len(images) == 0 {
			replaced = append(replaced, "generation")
		}
		fmt.Fprintf(stdout, "upgraded=%s\n", strings.Join(append(replaced, images...), ","))
	}
	return nil
}

func (o Options) runtimeActivation() (bool, error) {
	if o.unitActive() {
		return true, nil
	}
	if _, err := o.operate(daemon.OperatorStatus); err == nil {
		if o.Reload == nil {
			return false, fmt.Errorf("drain and stop the externally run daemon before changing the runtime")
		}
		return true, nil
	}
	return false, nil
}

// A release change always requires an empty host. Check before staging
// and again under owned maintenance before any publication.
func (o Options) checkUpgrade() error {
	reply, err := o.operate(daemon.OperatorStatus)
	if err != nil {
		if o.unitActive() {
			return restartVerdict(true, reply, err)
		}
		work := o.workDir()
		if cfg, err := loadHost(o.configPath()); err == nil && cfg.WorkDir != "" {
			work = cfg.WorkDir
		}
		entries, err := os.ReadDir(filepath.Join(work, "grants"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("%w: start the daemon and drain its recorded grants before upgrade", errGrantsLive)
		}
		return nil
	}
	if reply.Grants != 0 {
		return fmt.Errorf("%w: drain the host before upgrade", errGrantsLive)
	}
	return nil
}

func catalogAssetReady(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o644
}

func catalogImageReady(img daemon.Image) bool {
	if !catalogAssetReady(img.Kernel) || !catalogAssetReady(img.Rootfs) {
		return false
	}
	got, err := isolated.Digest(img.Kernel, img.Rootfs)
	return err == nil && got == img.Hash
}

// prepareCatalogImage verifies a release pair before publishing its directory.
// Existing paths are immutable while any catalog or grant can use them.
func prepareCatalogImage(opts Options, base, kernelName string, entry IndexImage, installed []daemon.Image) (daemon.Image, error) {
	dir := filepath.Join(opts.State, "images")
	hash := entry.Hash
	dest := filepath.Join(dir, hash)
	image := daemon.Image{ID: entry.ID, Kernel: filepath.Join(dest, "kernel"), Rootfs: filepath.Join(dest, "rootfs"), Hash: hash}
	if catalogImageReady(image) {
		return image, entry.verifyAssets(image.Kernel, image.Rootfs)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return daemon.Image{}, wrap("upgrade", err)
	}
	stage, err := os.MkdirTemp(dir, ".catalog-")
	if err != nil {
		return daemon.Image{}, wrap("upgrade", err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := opts.markDirectory(stage, hash); err != nil {
		return daemon.Image{}, err
	}
	budget, err := availableCatalogBytes(dir, opts.catalogBytes)
	if err != nil {
		return daemon.Image{}, err
	}
	stagedKernel := filepath.Join(stage, "kernel")
	stagedRootfs := filepath.Join(stage, "rootfs")
	if err := entry.fetchRootfs(base, stagedRootfs, budget); err != nil {
		return daemon.Image{}, err
	}
	// A local kernel is safe to reuse only if it verifies with this rootfs.
	if len(installed) != 0 && catalogAssetReady(installed[0].Kernel) {
		kernel := installed[0].Kernel
		if got, err := isolated.Digest(kernel, stagedRootfs); err == nil && got == hash {
			if stat, err := os.Stat(kernel); err == nil {
				if stat.Size() > budget.remaining {
					return daemon.Image{}, errCatalogFull
				}
				if os.Link(kernel, stagedKernel) == nil {
					budget.remaining -= stat.Size()
				}
			}
		}
	}
	if !fileExists(stagedKernel) {
		if err := fetchTo(base+"/"+url.PathEscape(filepath.Base(kernelName)), stagedKernel, budget); err != nil {
			return daemon.Image{}, err
		}
	}
	if sum, err := isolated.Digest(stagedKernel, stagedRootfs); err != nil || sum != hash {
		return daemon.Image{}, fmt.Errorf("catalog hash does not match kernel+rootfs on disk")
	}
	if err := entry.verifyAssets(stagedKernel, stagedRootfs); err != nil {
		return daemon.Image{}, err
	}
	if !catalogAssetReady(stagedKernel) || !catalogAssetReady(stagedRootfs) {
		return daemon.Image{}, errors.New("staged catalog permissions invalid")
	}
	if err := os.Chmod(stage, 0o755); err != nil {
		return daemon.Image{}, err
	}
	if err := hostplatform.SyncDir(stage); err != nil {
		return daemon.Image{}, err
	}
	if err := os.Rename(stage, dest); err != nil {
		if catalogImageReady(image) {
			return image, entry.verifyAssets(image.Kernel, image.Rootfs)
		}
		if _, statErr := os.Stat(dest); statErr != nil {
			return daemon.Image{}, err
		}
		// A damaged directory may still be named in active configuration.
		// Publish a separate replacement and update the reference last.
		image.Kernel, image.Rootfs = stagedKernel, stagedRootfs
		keep = true
	}
	if err := hostplatform.SyncDir(dir); err != nil {
		return daemon.Image{}, err
	}
	if err := hostplatform.SyncDir(opts.State); err != nil {
		return daemon.Image{}, err
	}
	return image, nil
}

type stagedFile struct {
	name, dest, tmp, want string
}

func stageReleaseBinary(base string, item stagedFile) error {
	if err := fetchURL(base+"/"+item.name, item.tmp); err != nil {
		return err
	}
	if err := verifyChecksum(item.tmp, item.want); err != nil {
		return err
	}
	if err := requireLinuxAMD64(item.tmp); err != nil {
		return err
	}
	if err := os.Chmod(item.tmp, 0o755); err != nil {
		return err
	}
	f, err := os.Open(item.tmp)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func verifyChecksum(path, want string) error {
	got, err := fileSHA256(path)
	if err != nil {
		return err
	}
	if got != want {
		return wrap("upgrade", fmt.Errorf("checksum mismatch"))
	}
	return nil
}

func fileMatches(path, want string) bool {
	got, err := fileSHA256(path)
	return err == nil && got == want
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", wrap("upgrade", err)
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", wrap("upgrade", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
