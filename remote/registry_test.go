package remote

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/execenvtest"
	"github.com/sudosylabs/execenv/internal/testhost"
	"github.com/sudosylabs/execenv/memory"
)

type retiringEnv struct {
	execenv.Env
	epoch   string
	retired chan struct{}
}

func (e *retiringEnv) ID() execenv.ID           { return "grant" }
func (e *retiringEnv) Epoch() string            { return e.epoch }
func (e *retiringEnv) Retired() <-chan struct{} { return e.retired }

func (e *retiringEnv) ControlStatus(context.Context) (execenv.ControlReceipt, error) {
	return execenv.ControlReceipt{
		Fence: execenv.ProjectionFence{ExecutionGrantID: e.ID(), EnvironmentEpoch: e.epoch, FenceRevision: 2},
		State: execenv.ControlRevoked, Confirmed: true,
	}, nil
}

func TestRegistryForgetsOnlyTheRetiredEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		defer close(done)
		h := &server{envs: map[execenv.ID]execenv.Env{}, done: done}
		old := &retiringEnv{epoch: "old", retired: make(chan struct{})}
		current := &retiringEnv{epoch: "current", retired: make(chan struct{})}
		h.remember(old)
		h.remember(current)
		close(old.retired)
		synctest.Wait()
		if got, err := h.env(current.ID(), current.Epoch()); got != current || err != nil {
			t.Fatalf("retirement removed a replacement: %v", err)
		}
		close(current.retired)
		synctest.Wait()
		if _, err := h.env(current.ID(), current.Epoch()); err != execenv.ErrRevoked {
			t.Fatalf("retired epoch is still registered: %v", err)
		}
		if receipt, ok := h.controlReceipt(current.ID(), current.Epoch()); !ok || receipt.State != execenv.ControlRevoked {
			t.Fatalf("retirement dropped the control receipt: %+v", receipt)
		}
	})
}

func TestOriginalHandleRevokesAfterServerRestart(t *testing.T) {
	for _, name := range []string{"live", "lost", "fenced", "frozen", "no-lookup"} {
		lost := name == "lost"
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			host, err := testhost.New(t, memory.Config{Images: []execenv.Image{"default"}, Capacity: execenv.DefaultGrant})
			if err != nil {
				t.Fatal(err)
			}
			var inner execenv.Host = host
			if name == "no-lookup" {
				// Expose only the public Host interface, without LookupEpoch.
				inner = struct{ execenv.Host }{host}
			}
			serve := func(address string) (string, func()) {
				ln, err := net.Listen("tcp", address)
				if err != nil {
					t.Fatal(err)
				}
				sc, stop := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() {
					done <- Serve(sc, ln, inner, ServerConfig{Security: SecurityInsecureLocal, Token: []byte("fixture")})
				}()
				return ln.Addr().String(), sync.OnceFunc(func() { stop(); <-done })
			}
			addr, stop := serve("127.0.0.1:0")
			defer stop()
			client, err := New(Config{Address: addr, Security: SecurityInsecureLocal, Token: []byte("fixture")})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			spec := execenv.Spec{ID: "restart", Image: "default"}
			env, err := client.Ensure(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			local, err := host.LookupEpoch(spec.ID, env.Epoch())
			if err != nil {
				t.Fatal(err)
			}
			status, err := env.ControlStatus(ctx)
			if err != nil {
				t.Fatal(err)
			}
			status.Fence.FenceRevision++
			if _, err := env.Control(ctx, execenv.ControlRequest{Fence: status.Fence, State: execenv.ControlRunning}); err != nil {
				t.Fatal(err)
			}
			if _, err := env.Start(ctx, status.Fence, execenv.ProcessSpec{
				Tag: "live", PTY: &execenv.Window{Rows: 24, Cols: 80},
			}); err != nil {
				t.Fatal(err)
			}
			if name == "frozen" {
				status.Fence.FenceRevision++
				if _, err := env.Control(ctx, execenv.ControlRequest{Fence: status.Fence, State: execenv.ControlFrozen}); err != nil {
					t.Fatal(err)
				}
			}
			stop()
			for _, transport := range client.transports {
				transport.CloseIdleConnections()
			}
			if lost && !host.Lose(spec.ID) {
				t.Fatal("failed to record the lost occupancy")
			}
			_, stopNext := serve(addr)
			defer stopNext()
			if name == "no-lookup" {
				if err := env.Revoke(ctx); !errors.Is(err, execenv.ErrUnavailable) {
					t.Fatalf("unresolved scoped revoke: %v, want ErrUnavailable", err)
				}
				if got, err := local.Process(ctx, "live"); err != nil || !got.Running {
					t.Fatalf("original process after failed revoke: %+v %v", got, err)
				}
				// Re-establish the authoritative handle on the new server.
				again, err := client.Ensure(ctx, spec)
				if err != nil || again.Epoch() != env.Epoch() {
					t.Fatalf("re-ensure after restart: %v", err)
				}
			}
			if name == "frozen" {
				execenvtest.CheckClosedGate(t, env, status.Fence, execenv.ErrFrozen)
				status.Fence.FenceRevision++
				if _, err := env.Control(ctx, execenv.ControlRequest{Fence: status.Fence, State: execenv.ControlRunning}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := env.Process(ctx, "live")
			if lost {
				execenvtest.CheckClosedGate(t, env, status.Fence, execenv.ErrLost)
				if !errors.Is(err, execenv.ErrLost) {
					t.Fatalf("recovered process read = %v, want ErrLost", err)
				}
			} else if err != nil || !got.Running {
				t.Fatalf("recovered process not running: %+v, %v", got, err)
			}
			if name == "fenced" {
				status.Fence.FenceRevision++
				req := execenv.ControlRequest{Fence: status.Fence, State: execenv.ControlRevoked}
				for range 2 {
					r, err := env.Control(ctx, req)
					if err != nil || !r.Confirmed {
						t.Fatalf("fenced revoke: %+v %v", r, err)
					}
					if got, err := env.ControlStatus(ctx); err != nil || got != r {
						t.Fatalf("synchronous status: %+v %v", got, err)
					}
				}
				execenvtest.CheckClosedGate(t, env, status.Fence, execenv.ErrRevoked)
			}
			if err := env.Revoke(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := local.Process(ctx, "live"); !errors.Is(err, execenv.ErrRevoked) && !errors.Is(err, execenv.ErrLost) {
				t.Fatalf("old process call after revoke = %v", err)
			}
			if list, err := host.ListGrants(ctx); err != nil || len(list) != 0 {
				t.Fatalf("grants after revoke: %+v, %v", list, err)
			}
			if report, err := host.Ready(ctx); err != nil || report.MemoryBytes.Reserved != 0 {
				t.Fatalf("reservation after revoke: %+v, %v", report.MemoryBytes, err)
			}
			next, err := client.Ensure(ctx, spec)
			if err != nil || next.Epoch() == env.Epoch() {
				t.Fatalf("replacement ensure: %v", err)
			}
			// A second independent handle must reach the server with the old epoch.
			stale := &remoteEnv{client: client, id: spec.ID, epoch: env.Epoch()}
			if err := stale.Revoke(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := next.ControlStatus(ctx); err != nil {
				t.Fatalf("stale revoke removed the replacement: %v", err)
			}
			_ = next.Revoke(ctx)
		})
	}
}

func TestTerminalReceiptRetentionIsBounded(t *testing.T) {
	h := &server{}
	for i := range maxReceipts + 2 {
		f := execenv.ProjectionFence{ExecutionGrantID: execenv.ID(strconv.Itoa(i)), EnvironmentEpoch: "e", FenceRevision: 1}
		h.publishLocked(execenv.ControlReceipt{State: execenv.ControlRevoked, Fence: f, Confirmed: true})
	}
	if len(h.receipts) != maxReceipts || len(h.receiptOrder) != maxReceipts {
		t.Fatal("unbounded receipt history")
	}
	if _, ok := h.controlReceipt("1", "e"); ok {
		t.Fatal("oldest entry retained")
	}
	if _, ok := h.controlReceipt("2", "e"); !ok {
		t.Fatal("premature eviction")
	}
}
