package lifetime

import (
	"context"

	"github.com/sudosylabs/execenv"
)

func (w *watched) ReleaseProcess(ctx context.Context, fence execenv.ProjectionFence, process execenv.ProcessInfo) error {
	env, ok := w.Env.(execenv.ProcessReleaser)
	if !ok {
		return execenv.ErrFeature
	}
	w.t.Touch()
	return env.ReleaseProcess(ctx, fence, process)
}
