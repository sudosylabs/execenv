package procs

import (
	"context"

	"github.com/sudosylabs/execenv"
)

// Release reserves the incarnation while its backend forgets it. A retry
// after an ambiguous reply is safe, including after reuse of the tag.
func (m *Manager) Release(ctx context.Context, info execenv.ProcessInfo, release func(context.Context, execenv.ProcessInfo) error) error {
	if err := execenv.ValidateProcessIdentity(info); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.guard(); err != nil {
		return err
	}
	p := m.procs[info.Tag]
	if p == nil {
		return nil
	}
	if p.backend == nil || p.backend.PID() != info.PID || !p.started.Equal(info.Started) {
		return execenv.ErrConflict
	}
	if !p.exited || !p.streamDone || p.streaming > 0 || p.attached > 0 || p.releasing {
		return execenv.ErrBusy
	}
	if release != nil {
		p.releasing = true
		m.mu.Unlock()
		err := release(ctx, info)
		m.mu.Lock()
		p.releasing = false
		if err != nil {
			return err
		}
	}
	delete(m.procs, info.Tag)
	return nil
}
