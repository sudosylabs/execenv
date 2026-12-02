package isolated

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sudosylabs/execenv/internal/start"
	"github.com/sudosylabs/execenv/internal/unixsock"
)

func TestCancelSilentGuestHandshake(t *testing.T) {
	msg, err := start.New("fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		exchange  func(net.Conn) error
		lines     int
		connected bool
	}{
		{name: "CONNECT", lines: 1},
		{name: "start", lines: 1, connected: true, exchange: func(c net.Conn) error { return start.Send(c, msg) }},
		{name: "probe", lines: 1, connected: true, exchange: start.Probe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "eh-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			path := filepath.Join(dir, "sock")
			ln, err := unixsock.Listen(path)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				conn, err := dialGuest(ctx, path, start.Port)
				if err == nil {
					defer conn.Close()
					err = guestHandshake(ctx, conn, func() error { return tc.exchange(conn) })
				}
				result <- err
			}()
			peer, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			_ = peer.SetDeadline(time.Now().Add(2 * time.Second))
			r := bufio.NewReader(peer)
			if tc.connected {
				if _, err := r.ReadString('\n'); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(peer, "OK\n"); err != nil {
					t.Fatal(err)
				}
			}
			for range tc.lines {
				if _, err := r.ReadString('\n'); err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled handshake = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("canceled exchange remained blocked")
			}
			if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
				t.Fatalf("peer did not close: %v", err)
			}
		})
	}
}

func TestGuestHandshakeClearsContextDeadline(t *testing.T) {
	host, peer := net.Pipe()
	defer host.Close()
	defer peer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	go func() { _, _ = io.WriteString(peer, "OK\n") }()
	if err := guestHandshake(ctx, host, func() error {
		_, err := bufio.NewReader(host).ReadString('\n')
		return err
	}); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	go func() { _, _ = io.WriteString(peer, "later") }()
	buf := make([]byte, len("later"))
	if _, err := io.ReadFull(host, buf); err != nil || string(buf) != "later" {
		t.Fatalf("link failed after handshake ended: %v", err)
	}
}
