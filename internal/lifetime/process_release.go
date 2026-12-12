package lifetime

import (
	"context"

	"github.com/sudosylabs/execenv"
)

func (w *watched) ReleaseProcess(ctx context.Context, fence execenv.ProjectionFence, process execenv.ProcessInfo) error {
	w.t.Touch()
	return w.Env.ReleaseProcess(ctx, fence, process)
}
