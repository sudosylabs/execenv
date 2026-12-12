package execenvtest

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
)

func runGrants(t *testing.T, factory Factory) {
	t.Helper()

	t.Run("grants are listed and followed through freeze and revoke", func(t *testing.T) {
		host := factory(t, Config{})
		env, fence := occupyRunning(t, host, "followed")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		listed, err := host.ListGrants(ctx)
		if err != nil || len(listed) != 1 || listed[0].ID != "followed" || listed[0].Epoch != env.Epoch() || listed[0].State != execenv.GrantRunning || listed[0].Image != "default" {
			t.Fatalf("ListGrants() = %+v, %v", listed, err)
		}
		if listed[0].Started.IsZero() || listed[0].Resources.MemoryBytes == 0 {
			t.Fatalf("listed grant lacks its details: %+v", listed[0])
		}
		if g, err := host.WaitGrant(ctx, "followed"); err != nil || g.State != execenv.GrantRunning {
			t.Fatalf("WaitGrant() = %+v, %v", g, err)
		}
		w, err := host.WatchGrant(ctx, "followed")
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if g, err := w.Next(ctx); err != nil || g.State != execenv.GrantRunning {
			t.Fatalf("first watched state = %+v, %v", g, err)
		}
		frozen := fence
		frozen.FenceRevision++
		if _, err := env.Control(ctx, execenv.ControlRequest{Fence: frozen, State: execenv.ControlFrozen}); err != nil {
			t.Fatal(err)
		}
		if g, err := w.Next(ctx); err != nil || g.State != execenv.GrantFrozen || g.FenceRevision != frozen.FenceRevision {
			t.Fatalf("watched freeze = %+v, %v", g, err)
		}
		all, err := host.WatchHost(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer all.Close()
		for {
			ev, err := all.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ev.Grant != nil && ev.Grant.Epoch == env.Epoch() {
				break
			}
		}
		terminal := frozen
		terminal.FenceRevision++
		if _, err := env.Control(ctx, execenv.ControlRequest{Fence: terminal, State: execenv.ControlRevoked}); err != nil {
			t.Fatal(err)
		}
		replacement, err := host.Ensure(ctx, execenv.Spec{ID: env.ID(), Image: "default"})
		if err != nil {
			t.Fatal(err)
		}
		for {
			ev, err := all.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ev.Grant == nil {
				continue
			}
			if ev.Grant.Epoch != env.Epoch() || ev.Grant.FenceRevision != terminal.FenceRevision || ev.Grant.State != execenv.GrantRevoked {
				t.Fatalf("host lost terminal revision: %+v", ev.Grant)
			}
			break
		}
		if err := replacement.Revoke(ctx); err != nil {
			t.Fatal(err)
		}
		if g, err := w.Next(ctx); err != nil || g.State != execenv.GrantRevoked || g.FenceRevision != terminal.FenceRevision {
			t.Fatalf("watched revoke = %+v, %v", g, err)
		}
		if _, err := w.Next(ctx); !errors.Is(err, io.EOF) {
			t.Fatalf("watch after revoke = %v, want io.EOF", err)
		}
		if listed, err := host.ListGrants(ctx); err != nil || len(listed) != 0 {
			t.Fatalf("ListGrants() after revoke = %+v, %v", listed, err)
		}
	})

	t.Run("grant watches keep their epoch and own their labels", func(t *testing.T) {
		host := factory(t, Config{})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		labels := map[string]string{"group": "original"}
		spec := execenv.Spec{ID: "reuse-watch", Image: "default", Labels: labels}
		first, err := host.Ensure(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		labels["group"] = "changed by caller"
		spec.Labels = map[string]string{"group": "original"}
		if same, err := host.Ensure(ctx, spec); err != nil || same.Epoch() != first.Epoch() {
			t.Fatalf("idempotent ensure changed after caller mutation: %v", err)
		}
		list, err := host.ListGrants(ctx)
		if err != nil || len(list) != 1 || list[0].Labels["group"] != "original" {
			t.Fatalf("list after caller mutation = %+v, %v", list, err)
		}
		list[0].Labels["group"] = "changed by reader"
		old, err := host.WatchGrant(ctx, spec.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer old.Close()
		event, err := old.Next(ctx)
		if err != nil || event.Labels["group"] != "original" {
			t.Fatalf("watch after list mutation = %+v, %v", event, err)
		}
		event.Labels["group"] = "changed by watcher"
		concurrent, err := host.WatchGrant(ctx, spec.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer concurrent.Close()
		if g, err := concurrent.Next(ctx); err != nil || g.Labels["group"] != "original" {
			t.Fatalf("second watcher returned changed labels: %+v, %v", g, err)
		}
		if err := first.Revoke(ctx); err != nil {
			t.Fatal(err)
		}
		second, err := host.Ensure(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		defer second.Revoke(ctx)
		if g, err := old.Next(ctx); err != nil || g.State != execenv.GrantRevoked || g.Epoch != first.Epoch() {
			t.Fatalf("old subscription terminal event = %+v, %v", g, err)
		}
		if _, err := old.Next(ctx); !errors.Is(err, io.EOF) {
			t.Fatalf("old subscription remained active: %v", err)
		}
		fresh, err := host.WatchGrant(ctx, spec.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer fresh.Close()
		if g, err := fresh.Next(ctx); err != nil || g.Epoch != second.Epoch() {
			t.Fatalf("replacement watch = %+v, %v", g, err)
		}
	})

	t.Run("an unknown grant is not found", func(t *testing.T) {
		host := factory(t, Config{})
		if _, err := host.WaitGrant(t.Context(), "nobody"); !errors.Is(err, execenv.ErrNotFound) {
			t.Fatalf("WaitGrant() = %v, want ErrNotFound", err)
		}
		if _, err := host.WatchGrant(t.Context(), "nobody"); !errors.Is(err, execenv.ErrNotFound) {
			t.Fatalf("WatchGrant() = %v, want ErrNotFound", err)
		}
	})

	t.Run("the host watch reports grants and capacity", func(t *testing.T) {
		host := factory(t, Config{})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		w, err := host.WatchHost(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		ev, err := w.Next(ctx)
		if err != nil || ev.Capacity == nil || ev.Capacity.MemoryBytes.Reserved != 0 {
			t.Fatalf("first host event = %+v, %v", ev, err)
		}
		env, _ := occupyRunning(t, host, "watched")
		var sawGrant, sawCapacity bool
		for !sawGrant || !sawCapacity {
			ev, err := w.Next(ctx)
			if err != nil {
				t.Fatalf("host watch = %v (grant %v, capacity %v)", err, sawGrant, sawCapacity)
			}
			if ev.Grant != nil && ev.Grant.ID == "watched" && ev.Grant.State == execenv.GrantRunning && ev.Grant.Epoch == env.Epoch() {
				sawGrant = true
			}
			if ev.Capacity != nil && ev.Capacity.MemoryBytes.Reserved > 0 {
				sawCapacity = true
			}
		}
	})
}
