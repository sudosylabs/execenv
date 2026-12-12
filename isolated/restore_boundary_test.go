package isolated

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/sudosylabs/execenv"
)

func TestFailedSaveNeverResumesVCPUs(t *testing.T) {
	var mu sync.Mutex
	var steps []string
	record := func(step string) { mu.Lock(); defer mu.Unlock(); steps = append(steps, step) }
	sock := monitorSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/snapshot/create" {
			record("save")
			w.WriteHeader(500)
			return
		}
		var v struct{ State string }
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			t.Error(err)
		}
		record(v.State)
		w.WriteHeader(204)
	}))
	jail := t.TempDir()
	if err := os.Mkdir(filepath.Join(jail, "root"), 0700); err != nil {
		t.Fatal(err)
	}
	p := &processInstance{api: sock, rec: machine{Jail: jail, UID: os.Getuid()}, signal: func(_ context.Context, _ int, _ uint64, stop bool) error {
		if stop {
			record("stop")
		} else {
			record("continue")
		}
		return nil
	}}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(t.Context(), filepath.Join(jail, "saved")); err == nil {
		t.Fatal("failed save acknowledged")
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(steps, []string{"continue", "Paused", "stop", "continue", "save", "stop"}) {
		t.Fatalf("transition order %v", steps)
	}
}

func TestInterruptedRestoreNeverReplaysMemory(t *testing.T) {
	l := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, l)
	spec := execenv.Spec{ID: "kept", Image: "default"}
	v, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	f := runningFence(t, v)
	e := v.(*environment)
	if ran, err := e.control.Idle(t.Context(), func(done execenv.ControlReceipt) error { return e.suspend(t.Context(), done) }); !ran || err != nil {
		t.Fatalf("suspend: %v", err)
	}
	f.FenceRevision++
	// Model loss of the daemon between resume and the confirmation write.
	// Use the exact state that was durable when launch could advance the disk.
	var checkpoint grantState
	e.control.SetPersistence(func(r execenv.ControlReceipt) error {
		if r.Confirmed {
			states, _, err := loadStates(h.cfg.WorkDir)
			if err != nil {
				return err
			}
			checkpoint = states[v.ID()]
			return nil
		}
		return e.persistReceipt(r)
	})
	if _, err := v.Control(t.Context(), execenv.ControlRequest{Fence: f, State: execenv.ControlRunning}); err != nil {
		t.Fatal(err)
	}
	if !checkpoint.Restoring || checkpoint.Receipt.Confirmed || checkpoint.Receipt.Fence != f {
		t.Fatal("missing resume checkpoint")
	}
	h = restart(t, h)
	if _, err := h.Ensure(t.Context(), spec); !errors.Is(err, execenv.ErrLost) {
		t.Fatalf("replayed obsolete memory: %v", err)
	}
	if l.restores != 1 {
		t.Fatalf("restored %d times", l.restores)
	}
}
