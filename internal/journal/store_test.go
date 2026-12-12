package journal

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/content"
)

func testStore(t *testing.T) *content.Store {
	t.Helper()
	store, err := content.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// testUpload stores body and registers it, as the agent does.
func testUpload(t *testing.T, j *Journal, fence execenv.ProjectionFence, body string) (execenv.ContentReference, error) {
	t.Helper()
	blob, err := j.Receive(strings.NewReader(body))
	if err != nil {
		return execenv.ContentReference{}, err
	}
	defer j.Release(blob)
	return j.Upload(fence, blob)
}

func TestIdleExpiryAndRejectedRegistrationReclaimBodies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := New(t.TempDir(), testStore(t), nil, nil)
		defer j.Close()
		fence := execenv.ProjectionFence{ExecutionGrantID: "grant", EnvironmentEpoch: "epoch", FenceRevision: 1}
		blob, err := j.Receive(strings.NewReader("pending"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := j.Upload(fence, blob); err != nil {
			t.Fatal(err)
		}
		j.Release(blob)
		if !j.store.Has(blob) {
			t.Fatal("live body reclaimed")
		}
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		if j.store.Has(blob) {
			t.Fatal("expired body retained without further activity")
		}
		abandoned, err := j.Receive(strings.NewReader("dropped"))
		if err != nil {
			t.Fatal(err)
		}
		j.Release(abandoned)
		if j.store.Has(abandoned) {
			t.Fatal("unregistered body retained")
		}
	})
}

func TestQuotaReceiveCollectsUnreferencedBodiesBeforeReturning(t *testing.T) {
	j := New(t.TempDir(), testStore(t), nil, nil)
	defer j.Close()
	orphan, err := j.store.Put(strings.NewReader("old"))
	if err != nil {
		t.Fatal(err)
	}
	limited := iotest.ErrReader(syscall.ENOSPC)
	if _, err := j.Receive(limited); !errors.Is(err, execenv.ErrQuota) {
		t.Fatalf("quota: %v", err)
	}
	if j.store.Has(orphan) {
		t.Fatal("unreferenced data survived quota rejection")
	}
}
