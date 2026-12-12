package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sudosylabs/execenv/internal/hostplatform"
)

func TestMainAcknowledgesSelectedReleaseOnlyAfterStartup(t *testing.T) {
	t.Parallel()
	socket := shortSocket(t)
	config := writeConfig(t, `{
        "listen":"127.0.0.1:0","token":"secret","security":"insecure_local","adapter":"memory",
        "capacity":{"cpu_millis":2000,"memory_bytes":1073741824,"disk_bytes":4294967296},
        "operator_socket":"`+socket+`"
    }`)
	root := filepath.Join(t.TempDir(), "lib", "execenv")
	generation := "release-123"
	dir := filepath.Join(root, generation)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(config, filepath.Join(dir, "host.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(generation, filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "current", "host.json"), config); err != nil {
		t.Fatal(err)
	}
	m := hostplatform.Maintenance{Owner: "private activation", Phase: hostplatform.Publishing, Generation: generation}
	if err := m.Save(config); err != nil {
		t.Fatal(err)
	}
	if err := Main(t.Context(), config); err == nil || !strings.Contains(err.Error(), "different releases") {
		t.Fatalf("unmatched binary: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "execenv")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Main(ctx, config) }()
	for {
		reply, err := Operate(ctx, socket, OperatorStatus)
		if err == nil {
			if reply.Activation != m.Acknowledgement() || reply.Generation != generation || reply.State != DrainDrained {
				t.Fatalf("startup reply = %+v", reply)
			}
			break
		}
		select {
		case err := <-done:
			t.Fatalf("daemon exited before acknowledgement: %v", err)
		case <-ctx.Done():
			t.Fatal("missing startup acknowledgement")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := Operate(ctx, socket, OperatorUndrain); err == nil {
		t.Fatal("admitted before confirmation")
	}
	if _, err := ReleaseAdmission(ctx, socket, m.Owner, true); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
