// The same fixture is built against the released module and the candidate.
// Its daemon uses the loopback-only memory adapter, never a production host.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/remote"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	if os.Args[1] == "serve" {
		return daemon.Run(ctx, daemon.Config{
			Listen: os.Args[2], Token: os.Getenv("COMPAT_TOKEN"), Security: "insecure_local", Adapter: "memory",
			Images: []daemon.Image{{ID: "default"}}, Capacity: daemon.Resources{CPUMillis: 2000, MemoryBytes: 1 << 30, DiskBytes: 4 << 30},
		}, slog.New(slog.DiscardHandler))
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		return err
	}
	token := rand.Text()
	server := exec.CommandContext(ctx, os.Args[1], "serve", addr)
	server.Env = append(os.Environ(), "COMPAT_TOKEN="+token)
	server.Stderr = os.Stderr
	if err := server.Start(); err != nil {
		return err
	}
	defer func() { _ = server.Process.Kill(); _ = server.Wait() }()
	var c *remote.Client
	for {
		c, err = remote.New(remote.Config{Address: addr, Token: []byte(token), Security: remote.SecurityInsecureLocal, Timeout: time.Second})
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cross-version handshake: %w", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer c.Close()
	if _, err := c.Ready(ctx); err != nil {
		return err
	}
	env, err := c.Ensure(ctx, execenv.Spec{ID: "compat", Image: "default"})
	if err != nil {
		return err
	}
	fence := execenv.ProjectionFence{ExecutionGrantID: env.ID(), EnvironmentEpoch: env.Epoch(), FenceRevision: 1}
	if _, err := env.Control(ctx, execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
		return err
	}
	spec := execenv.ProcessSpec{Tag: "cmd", Argv: []string{"echo", "ok"}}
	info, err := env.Start(ctx, fence, spec)
	if err != nil {
		return err
	}
	a, err := env.AttachProcess(ctx, spec.Tag, nil)
	if err != nil {
		return err
	}
	defer a.Close()
	var offset uint64
	for {
		ev, err := a.Next(ctx)
		if err != nil {
			return err
		}
		if ev.Kind == execenv.OutputExit {
			if ev.Exit != (execenv.ExitStatus{}) || offset != 3 {
				return errors.New("incompatible exit or transcript length")
			}
			break
		}
		if ev.Stream != execenv.StreamStdout || ev.Offset != offset || ev.Kind != execenv.OutputData {
			return errors.New("incompatible output event")
		}
		offset += uint64(len(ev.Data))
	}
	if _, err := env.Process(ctx, "missing"); !errors.Is(err, execenv.ErrNotFound) {
		return errors.New("missing error detail")
	}
	if release, ok := env.(interface {
		ReleaseProcess(context.Context, execenv.ProjectionFence, execenv.ProcessInfo) error
	}); ok {
		if err := release.ReleaseProcess(ctx, fence, info); !errors.Is(err, execenv.ErrFeature) {
			return errors.New("optional process release was not negotiated")
		}
	}
	return env.Revoke(ctx)
}
