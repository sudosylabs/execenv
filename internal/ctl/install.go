package ctl

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/internal/hostplatform"
)

// Install fetches one catalog id from the release channel onto an already
// bootstrapped host, then restarts a running daemon so it serves the disk.
// It does not occupy grants and does not pull at Ensure time. The host
// token is left untouched. It refuses, before changing anything, to restart
// a daemon that holds grants unless opts.Force is set.
func Install(opts Options, id string, stdout io.Writer) error {
	opts = opts.resolved()
	if id == "" {
		return wrap("install", execenv.ErrInvalid)
	}
	lock, err := opts.lockConfig()
	if err != nil {
		return wrap("install", fmt.Errorf("lock host configuration: %w", err))
	}
	defer lock.Close()
	if err := opts.requireIdle(); err != nil {
		return err
	}
	if err := opts.guardRestart(); err != nil {
		return wrap("install", err)
	}
	doc, err := loadHost(opts.configPath())
	if errors.Is(err, os.ErrNotExist) {
		return wrap("install", errors.New("host config missing; run execenvctl bootstrap first"))
	}
	if err != nil {
		return err
	}
	opts.catalogBytes = doc.CatalogBytes
	if _, err := opts.reclaim(); err != nil {
		return err
	}
	base, err := opts.releaseBase()
	if err != nil {
		return err
	}
	idx, err := opts.fetchIndex(base, nil)
	if err != nil {
		return err
	}
	entry, err := idx.lookup(id)
	if err != nil {
		return err
	}
	image, err := prepareCatalogImage(opts, base, idx.Kernel, entry, doc.Images)
	if err != nil {
		return wrap("install", err)
	}
	next := doc
	next.Images = append([]daemon.Image(nil), doc.Images...)
	upsertImage(&next, image)
	if err := opts.publishCatalog(doc, next, ""); err != nil {
		return wrap("install", err)
	}
	if _, err := opts.reclaim(); err != nil {
		return wrap("install", err)
	}
	if stdout != nil {
		fmt.Fprintf(stdout, "installed=%s\n", id)
		fmt.Fprintln(stdout, "hash=written to config")
	}
	return nil
}

// publishCatalog checks the drain reply after staging, then keeps admission
// held through the durable configuration write and startup acknowledgement.
func (o Options) publishCatalog(before, after daemon.Config, removing string) (result error) {
	m, reply, err := o.hold()
	if err != nil {
		return err
	}
	defer m.abort(&result)
	if !o.Force {
		if err := restartVerdict(m.Restart, reply, nil); err != nil {
			return err
		}
	}
	if removing != "" {
		if imageInUse(reply, removing) {
			return fmt.Errorf("%w: live grants were started from %s; revoke them first", errImageInUse, removing)
		}
		if reply.State == "" {
			if err := o.checkUpgrade(); err != nil {
				return err
			}
		}
	}
	m.Phase = hostplatform.Publishing
	if err := m.Save(o.configPath()); err != nil {
		return err
	}
	if err := daemon.Save(o.configPath(), after); err != nil {
		return err
	}
	if err := m.restart(); err != nil {
		return errors.Join(fmt.Errorf("activating catalog: %w", err), daemon.Save(o.configPath(), before))
	}
	return m.finish()
}

func restartUnit() error {
	out, err := exec.Command("systemctl", "restart", unitName).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl restart: %w", errTrim(out, err))
	}
	return nil
}
