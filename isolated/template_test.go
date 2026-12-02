package isolated

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/sudosylabs/execenv"
)

func TestTemplateNamesKeepTuplesAndCallerIDsApart(t *testing.T) {
	keys := []templateKey{
		{image: "a-b", shape: "c"},
		{image: "a", shape: "b-c"},
		{image: "a", shape: "b-c", net: true},
		{image: "a", shape: "b-c-net"},
	}
	root := t.TempDir()
	dirs := make(map[string]bool)
	for _, key := range keys {
		dir := key.directory(root, "")
		if dirs[dir] {
			t.Fatalf("directory is shared by multiple templates: %s", dir)
		}
		dirs[dir] = true
		if execenv.ValidateSpec(execenv.Spec{ID: key.identity(), Image: "image"}) == nil {
			t.Fatal("template runtime identity overlaps caller IDs")
		}
	}
}

type retryingTemplateBuilder struct {
	calls   int
	stopped bool
}

func (b *retryingTemplateBuilder) buildTemplate(context.Context, Image, Shape, *netAttach, string) (func(context.Context) error, error) {
	b.calls++
	if b.calls > 1 {
		return nil, nil
	}
	return func(context.Context) error {
		b.stopped = true
		return nil
	}, execenv.ErrUnavailable
}

func TestTemplateRetainsCapacityAndNetworkUntilStopped(t *testing.T) {
	h := testHost(t, func() error { return nil }, &recordingLauncher{})
	builder := &retryingTemplateBuilder{}
	attacher := &checkingAttacher{stopped: &builder.stopped}
	h.attach = attacher
	h.cfg.Allow = []string{"192.0.2.9"}
	record := &templateRecord{image: "default", shape: Shape{Name: "small", VCPUs: 1, MemoryBytes: 512 << 20}, net: true}
	record.dir = record.key().directory(h.cfg.WorkDir, "")
	h.templates.records[record.key()] = record
	h.buildOne(t.Context(), builder, *record)
	report, err := h.Ready(t.Context())
	if err != nil || len(report.Templates) != 1 || report.Templates[0].Ready ||
		report.MemoryBytes.Reserved != record.shape.MemoryBytes || attacher.releases != 0 {
		t.Fatalf("unfinished template ownership = %+v, %v", report, err)
	}
	h.buildOne(t.Context(), builder, *record)
	report, err = h.Ready(t.Context())
	if err != nil || !report.Templates[0].Ready || report.MemoryBytes.Reserved != 0 || attacher.releases != 2 {
		t.Fatalf("template retry = %+v, %v, network releases %d", report, err, attacher.releases)
	}
}

type checkingAttacher struct {
	stopped  *bool
	releases int
}

func (a *checkingAttacher) Setup(execenv.ID, []string) (*netAttach, error) {
	return &netAttach{cleanup: func() error {
		if !*a.stopped {
			return execenv.ErrBusy
		}
		a.releases++
		return nil
	}}, nil
}

func TestSnapshotCreationFailurePreservesLoadAndPreviousPair(t *testing.T) {
	root := t.TempDir()
	jail := filepath.Join(root, "jail")
	target := filepath.Join(root, "previous")
	for _, dir := range []string{filepath.Join(jail, "root"), target} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{jailState, jailMemory} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(dir), 0o400); err != nil {
				t.Fatal(err)
			}
		}
	}
	sock := monitorSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		hostRoot := filepath.Join(jail, "root")
		output := filepath.Join(hostRoot, req["snapshot_path"])
		if filepath.Dir(output) == hostRoot {
			t.Error("save opened a load input")
		}
		if err := os.WriteFile(output, []byte("partially saved state"), 0o600); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	m := newMonitor(sock)
	defer m.close()
	p := &processInstance{rec: machine{Jail: jail, UID: os.Getuid()}}
	if err := p.savePair(t.Context(), m, target, 0o600); !errors.Is(err, execenv.ErrUnavailable) {
		t.Fatalf("save failure = %v", err)
	}
	for _, dir := range []string{filepath.Join(jail, "root"), target} {
		for _, name := range []string{jailState, jailMemory} {
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || string(got) != dir {
				t.Fatal("snapshot failure changed an existing pair")
			}
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
			t.Fatalf("partial files were retained: %+v, %v", entries, err)
		}
	}
}
