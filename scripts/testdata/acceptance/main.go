// Run only on a dedicated Linux release runner, once per production disk.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/isolated"
)

var probes = map[string]string{
	"fixture": "printf ok",
	"python":  `python3 -c 'import tempfile; f=tempfile.TemporaryFile(); f.write(b"x"); print("ok",end="")'`,
	"node":    `node -e 'process.stdout.write("ok")'`,
	"go": `printf '%s\n' 'package main' 'import "fmt"' 'func main(){fmt.Print("ok")}' > main.go
go run main.go`,
	"java": `test -x "$JAVA_HOME/bin/javac"
printf '%s\n' 'class Main { public static void main(String[] args) { System.out.print("ok"); } }' > Main.java
javac Main.java
java -Djava.io.tmpdir="$TMPDIR" Main`,
	"default": `python3 -c 'print("ok",end="")'`,
}

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: catalog-acceptance IMAGE KERNEL DISK")
		os.Exit(2)
	}
	if err := accept(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		fmt.Fprintln(os.Stderr, "catalog boot or toolchain acceptance failed")
		os.Exit(1)
	}
}

func accept(id, kernel, disk string) error {
	probe, ok := probes[id]
	if !ok {
		return execenv.ErrInvalid
	}
	kernel, err := filepath.Abs(kernel)
	if err != nil {
		return err
	}
	disk, err = filepath.Abs(disk)
	if err != nil {
		return err
	}
	hash, err := isolated.Digest(kernel, disk)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "catalog-acceptance-")
	if err != nil {
		return err
	}
	// Remove only a grant directory whose teardown is known to have succeeded.
	size := execenv.Resources{CPUMillis: 2000, MemoryBytes: 2 << 30, DiskBytes: 4 << 30}
	host, err := isolated.New(isolated.Config{WorkDir: dir, Capacity: size, Defaults: size, Images: []isolated.Image{{ID: execenv.Image(id), Kernel: kernel, Rootfs: disk, Hash: hash}}})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	env, err := host.Ensure(ctx, execenv.Spec{ID: "catalog-test", Image: execenv.Image(id)})
	if err != nil {
		return err
	}
	verifyErr := verify(ctx, env, probe)
	stop, done := context.WithTimeout(context.Background(), time.Minute)
	defer done()
	if err := env.Revoke(stop); err != nil {
		return err
	}
	return errors.Join(verifyErr, os.RemoveAll(dir))
}

func verify(ctx context.Context, env execenv.Env, probe string) error {
	fence := execenv.ProjectionFence{ExecutionGrantID: env.ID(), EnvironmentEpoch: env.Epoch(), FenceRevision: 1}
	if _, err := env.Control(ctx, execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
		return err
	}
	if _, err := env.InitializeProjection(ctx, execenv.ProjectionInitialization{Fence: fence, MutationID: "initialize"}); err != nil {
		return err
	}
	script := `test "$(id -u)" != 0
test "$TMPDIR" = "$HOME"
test -n "$HOME"
test "$PWD" = /workspace
file=$(mktemp "$TMPDIR/probe.XXXXXX")
printf writable > "$file"
test "$(cat "$file")" = writable
` + probe
	if _, err := env.Start(ctx, fence, execenv.ProcessSpec{Tag: "language", Argv: []string{"/bin/sh", "-eu", "-c", script}, Timeout: 3 * time.Minute}); err != nil {
		return err
	}
	a, err := env.AttachProcess(ctx, "language", nil)
	if err != nil {
		return err
	}
	defer a.Close()
	output := ""
	for {
		ev, err := a.Next(ctx)
		if err != nil {
			return err
		}
		switch ev.Kind {
		case execenv.OutputData:
			if ev.Stream == execenv.StreamStdout {
				if len(output)+len(ev.Data) > 2 {
					return execenv.ErrInvalid
				}
				output += string(ev.Data)
			}
		case execenv.OutputExit:
			if ev.Exit != (execenv.ExitStatus{}) || output != "ok" {
				return execenv.ErrUnavailable
			}
			return nil
		default:
			return execenv.ErrUnavailable
		}
	}
}
