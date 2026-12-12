package ctl

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/internal/hostplatform"
)

// The manager lock serializes writers. The durable owner closes the second
// admission path, through the operator socket, even across a daemon restart.
type maintenance struct {
	opts Options
	hostplatform.Maintenance
}

func (o Options) requireIdle() error {
	if prefix := o.managedPrefix(); prefix != "" && filepath.Clean(o.Prefix) != prefix {
		return errors.New("configured release belongs to a different --prefix")
	}
	m, err := hostplatform.ReadMaintenance(o.configPath())
	if err != nil {
		return err
	}
	if m.Owner != "" {
		return errors.New("unfinished maintenance, run execenvctl upgrade to recover")
	}
	return nil
}

// hold writes intent before asking the daemon to drain. The operator reply
// taken under that hold is the authoritative admission check.
func (o Options) hold() (*maintenance, daemon.OperatorReply, error) {
	var empty daemon.OperatorReply
	if err := o.requireIdle(); err != nil {
		return nil, empty, err
	}
	active := o.unitActive()
	status, err := o.operate(daemon.OperatorStatus)
	if err != nil && active {
		return nil, empty, restartVerdict(true, status, err)
	}
	if err == nil && !active && o.Reload == nil {
		return nil, empty, errors.New("drain and stop the externally run daemon before maintenance")
	}
	m := &maintenance{o, hostplatform.Maintenance{
		Owner: rand.Text(), Phase: hostplatform.Holding, Restart: active,
		Reopen: err != nil || status.State == daemon.DrainServing,
	}}
	if err := m.Save(o.configPath()); err != nil {
		return nil, empty, err
	}
	if err != nil {
		return m, empty, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	reply, err := daemon.HoldAdmission(ctx, o.socketPath(), m.Owner)
	if err != nil || reply.State != daemon.DrainDrained && reply.State != daemon.DrainDraining {
		// An older daemon cannot protect admission. It must migrate offline.
		if err == nil {
			err = errors.New("daemon did not hold admission")
		}
		if reply.Error != "" {
			return nil, empty, errors.Join(fmt.Errorf("drain and stop the daemon before migrating: %w", err), m.Clear(o.configPath()))
		}
		return nil, empty, errors.Join(err, m.finish())
	}
	return m, reply, nil
}

// finish first records a completed activation. A crash while releasing
// ownership can only replay release, never repeat a publication.
func (m *maintenance) finish() error {
	o := m.opts
	m.Phase = hostplatform.Confirmed
	if err := m.Save(o.configPath()); err != nil {
		return err
	}
	if err := o.boundary("confirmed"); err != nil {
		return err
	}
	if _, err := o.operate(daemon.OperatorStatus); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := daemon.ReleaseAdmission(ctx, o.socketPath(), m.Owner, m.Reopen); err != nil {
			return err
		}
	} else if m.Restart || o.unitActive() {
		return err
	}
	return m.Clear(o.configPath())
}

// An interrupted staging attempt has changed no selected generation.
func (m *maintenance) abort(result *error) {
	if m.Phase == hostplatform.Holding {
		*result = errors.Join(*result, m.finish())
	}
}

func (m *maintenance) restart() error {
	o := m.opts
	if m.Enable {
		if err := startUnit(o); err != nil {
			return err
		}
	} else if o.Reload != nil {
		if err := o.Reload(); err != nil {
			return err
		}
	} else if m.Restart {
		if err := restartUnit(); err != nil {
			return err
		}
	}
	if !m.Restart {
		return nil
	}
	return m.waitReady()
}

func (m *maintenance) waitReady() error {
	o := m.opts
	timeout := o.readyTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		reply, err := daemon.Operate(ctx, o.socketPath(), daemon.OperatorStatus)
		if err == nil && reply.Activation == m.Acknowledgement() && (m.Generation == "" || reply.Generation == m.Generation) &&
			(reply.State == daemon.DrainDrained || reply.State == daemon.DrainDraining || m.Phase == hostplatform.Confirmed && reply.State == daemon.DrainServing) {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("daemon did not acknowledge startup of the selected generation")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// recoverMaintenance runs under the same manager lock as publication. If
// selection had not started, no service restart is needed to release a hold.
func (o Options) recoverMaintenance() (bool, error) {
	record, err := hostplatform.ReadMaintenance(o.configPath())
	if err != nil || record.Owner == "" {
		return false, err
	}
	m := &maintenance{o, record}
	if m.Phase == hostplatform.Publishing {
		return true, m.activate()
	}
	if m.Phase == hostplatform.Confirmed && m.Restart {
		if _, err := o.operate(daemon.OperatorStatus); err != nil {
			if err := m.restart(); err != nil {
				return true, err
			}
		}
	}
	if m.Phase == hostplatform.Holding {
		if _, err := o.operate(daemon.OperatorStatus); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if _, err := daemon.HoldAdmission(ctx, o.socketPath(), m.Owner); err != nil {
				return true, err
			}
		}
	}
	return true, m.finish()
}
