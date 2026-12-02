package lifetime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sudosylabs/execenv"
)

type attachmentFixture struct {
	execenv.Attachment
	output chan execenv.Output
}

func (a attachmentFixture) Close() error { return nil }

func (a attachmentFixture) Next(ctx context.Context) (execenv.Output, error) {
	select {
	case out := <-a.output:
		return out, nil
	case <-ctx.Done():
		return execenv.Output{}, ctx.Err()
	}
}

func TestTimedOutReadKeepsAttachmentIdleHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expired := make(chan Reason, 1)
		timer := New(func(r Reason) { expired <- r })
		defer timer.Stop()
		timer.Start(0, time.Second)
		fake := attachmentFixture{output: make(chan execenv.Output, 1)}
		a := &heldAttachment{Attachment: fake, release: timer.Hold()}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := a.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("quiet read = %v", err)
		}
		time.Sleep(2 * time.Second)
		select {
		case <-expired:
			t.Fatal("idle elapsed while the quiet attachment was still held")
		default:
		}
		fake.output <- execenv.Output{Kind: execenv.OutputData}
		if _, err := a.Next(t.Context()); err != nil {
			t.Fatalf("later read = %v", err)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-expired:
		case <-time.After(2 * time.Second):
			t.Fatal("closing attachment did not make idle eligible")
		}
	})
}
