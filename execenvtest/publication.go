package execenvtest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/archive"
)

type pendingBody struct {
	io.Reader
	ready, resume chan struct{}
	once          sync.Once
}

func (b *pendingBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.ready); <-b.resume })
	return b.Reader.Read(p)
}

// Every adapter must let control advance while an earlier body is in flight.
func runPublication(t *testing.T, factory Factory) {
	t.Run("nil file streams are rejected", func(t *testing.T) {
		v, f := occupyRunning(t, factory(t, Config{}), "missing-body")
		if _, err := v.WriteFile(t.Context(), f, "file", nil, execenv.WriteOptions{}); !errors.Is(err, execenv.ErrInvalid) {
			t.Fatalf("write: %v", err)
		}
		if err := v.Import(t.Context(), f, "", nil); !errors.Is(err, execenv.ErrInvalid) {
			t.Fatalf("import: %v", err)
		}
	})
	for _, op := range []string{"write", "import", "upload"} {
		t.Run("advance during "+op, func(t *testing.T) {
			v, f := occupyRunning(t, factory(t, Config{}), "advance")
			var data bytes.Buffer
			w, err := archive.NewWriter(&data, archive.CodecZstd)
			if err != nil {
				t.Fatal(err)
			}
			if err := w.File("late", false, 1, bytes.NewBufferString("x")); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Close(); err != nil {
				t.Fatal(err)
			}
			body := &pendingBody{Reader: &data, ready: make(chan struct{}), resume: make(chan struct{})}
			release := sync.OnceFunc(func() { close(body.resume) })
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				var err error
				switch op {
				case "write":
					_, err = v.WriteFile(ctx, f, "late", body, execenv.WriteOptions{})
				case "import":
					err = v.Import(ctx, f, "", body)
				case "upload":
					_, err = v.UploadProjectionContent(ctx, f, body)
				}
				done <- err
			}()
			select {
			case <-body.ready:
			case err := <-done:
				t.Fatalf("body never received: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			next := f
			next.FenceRevision++
			if r, err := v.Control(ctx, execenv.ControlRequest{Fence: next, State: execenv.ControlRunning}); err != nil || !r.Confirmed {
				t.Fatalf("advance: %v", err)
			}
			release()
			select {
			case err := <-done:
				if !errors.Is(err, execenv.ErrConflict) {
					t.Fatalf("stale publication: %v", err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if _, err := v.Stat(ctx, "late", false); !errors.Is(err, execenv.ErrNotFound) {
				t.Fatalf("stale path: %v", err)
			}
		})
	}
}
