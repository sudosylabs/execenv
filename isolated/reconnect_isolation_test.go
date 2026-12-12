//go:build isolation && linux

package isolated

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/execenvtest"
)

// Keep a tagged input/output stream and a guest loopback connection open
// while replacing the host link, then while saving and restoring the VM.
// Reconnect at exact offsets and exercise the real allowlisted route too.
func TestLiveNetworkAndStreamsAcrossRestartAndResume(t *testing.T) {
	requireLive(t)
	spec := execenv.Spec{ID: "reconnect", Image: "default", Network: execenv.NetworkAllowlist}
	link := planAttach(spec.ID, nil)
	kernel, rootfs := os.Getenv("EXECENV_FIXTURE_KERNEL"), os.Getenv("EXECENV_FIXTURE_ROOTFS")
	digest, err := Digest(kernel, rootfs)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{WorkDir: t.TempDir(), Capacity: liveGrant, Defaults: liveGrant, Allow: []string{link.HostIP}, Images: []Image{{ID: "default", Kernel: kernel, Rootfs: rootfs, Hash: digest}}}
	open := func() (*Host, execenv.Env) {
		h, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { revokeAll(h) })
		env, err := h.Ensure(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if h.links.lease(spec.ID) != uint8(firstSubnet+guestCID(spec.ID)%subnetCount) {
			t.Fatal("fixture's dedicated subnet is occupied")
		}
		return h, env
	}
	h, env := open()
	fence := runningFence(t, env)
	port, _ := execenvtest.GuestPortListener(t)(t, env, fence, "127.0.0.1", "http")
	if _, err := env.Start(t.Context(), fence, execenv.ProcessSpec{Tag: "stream", Stdin: true, Argv: []string{"cat"}}); err != nil {
		t.Fatal(err)
	}
	var at uint64
	for stage := range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		if env.Epoch() != fence.EnvironmentEpoch {
			t.Fatal("unexpected replacement grant")
		}
		a, err := env.AttachProcess(ctx, "stream", map[execenv.Stream]uint64{execenv.StreamStdout: at})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		conn, err := env.ConnectPort(ctx, fence, port)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		body := fmt.Sprintf("stage-%d\n", stage)
		written, err := env.WriteInput(ctx, fence, "stream", at, []byte(body))
		if err != nil || written.From != at || written.To != at+uint64(len(body)) {
			t.Fatalf("input after stage %d: %v", stage, err)
		}
		if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || string(got) != "hello" {
			t.Fatal("loopback did not recover")
		}
		var buf []byte
		for len(buf) < len(body) {
			ev, err := a.Next(ctx)
			if err != nil || ev.Kind != execenv.OutputData || ev.Offset != at || ev.Stream != execenv.StreamStdout {
				t.Fatalf("stream discontinuity at %d: %v", at, err)
			}
			buf = append(buf, ev.Data...)
			at += uint64(len(ev.Data))
		}
		if string(buf) != body {
			t.Fatal("wrong output after reconnect")
		}
		_ = liveProbe(t, env, fence, fmt.Sprintf("route-%d", stage), "wget", "-q", "-T", "3", "-O", "/dev/null", localHTTP(t, link.HostIP))
		switch stage {
		case 0:
			h.crash()
			h, env = open()
		case 1:
			fence = liveResume(t, env, liveSuspend(t, env, fence))
		}
	}
}
