package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/hostplatform"
	"github.com/sudosylabs/execenv/isolated"
	"github.com/sudosylabs/execenv/memory"
	"github.com/sudosylabs/execenv/remote"
)

// Run binds its listener, constructs the configured adapter, then serves the existing
// remote contract. It does not invent a second grant protocol. The process
// stays inert (no grants) until Listen succeeds. With an OperatorSocket it
// also answers the local operator's drain requests there (see
// ServeOperator); that socket carries no grant operations.
func Run(ctx context.Context, cfg Config, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	ln, err := netListen(cfg.Listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	inner, err := newAdapter(cfg)
	if err != nil {
		return err
	}
	if dev, ok := inner.(*memory.Host); ok {
		defer dev.Close()
	}
	return serveListener(ctx, ln, inner, cfg, logger)
}

func netListen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, execenv.Error("listen", err)
	}
	return ln, nil
}

func serveListener(ctx context.Context, ln net.Listener, inner execenv.Host, cfg Config, logger *slog.Logger) error {
	if cfg.security() == remote.SecurityTLS {
		if err := execenv.RequireIsolated(inner); err != nil {
			_ = ln.Close()
			return err
		}
	}
	server := remote.ServerConfig{
		Security: cfg.security(),
		Token:    []byte(cfg.Token),
	}
	if cfg.security() == remote.SecurityTLS {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			_ = ln.Close()
			return execenv.Error("tls", execenv.ErrInvalid)
		}
		tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
		if cfg.TLSClientCA != "" {
			raw, err := os.ReadFile(cfg.TLSClientCA)
			if err != nil {
				_ = ln.Close()
				return execenv.Error("tls", execenv.ErrInvalid)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(raw) {
				_ = ln.Close()
				return execenv.Error("tls", execenv.ErrInvalid)
			}
			tlsConfig.ClientCAs = pool
			if cfg.Token == "" {
				tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
			} else {
				tlsConfig.ClientAuth = tls.VerifyClientCertIfGiven
			}
		}
		server.TLS = tlsConfig
	}
	ready := &readyListener{Listener: ln, ready: make(chan struct{}), onReady: func() { logger.Info("execenv listening", "detail", cfg.redacted()) }}
	if cfg.OperatorSocket != "" {
		d, err := newDrain(inner)
		if err != nil {
			_ = ln.Close()
			return err
		}
		d.generation = cfg.generation
		if m := cfg.maintenance; m.Owner != "" {
			d.activation = m.Acknowledgement()
			if m.Phase == hostplatform.Confirmed {
				d.lastOwner = m.Owner
				d.draining = !m.Reopen
				d.adapter.SetDraining(d.draining)
			} else {
				d.owner = m.Owner
				d.draining = true
				d.adapter.SetDraining(true)
			}
		}
		operator, err := listenOperator(cfg.OperatorSocket)
		if err != nil {
			_ = ln.Close()
			return err
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-ctx.Done():
				_ = operator.Close()
				return
			case <-ready.ready:
			}
			if err := d.serve(ctx, operator); err != nil {
				logger.Error("operator socket stopped", "err", err)
			}
		}()
		defer func() { _ = os.Remove(cfg.OperatorSocket) }()
		return remote.Serve(ctx, ready, inner, server)
	}
	return remote.Serve(ctx, ready, inner, server)
}

// Initialization is complete only after the remote server has accepted
// its configuration and entered the listener loop.
type readyListener struct {
	net.Listener
	once    sync.Once
	ready   chan struct{}
	onReady func()
}

func (ln *readyListener) Accept() (net.Conn, error) {
	ln.once.Do(func() { ln.onReady(); close(ln.ready) })
	return ln.Listener.Accept()
}

// Main is the command entry: load path, then Run until ctx ends.
func Main(ctx context.Context, configPath string) error {
	selected, generation, err := selectedConfig(configPath)
	if err != nil {
		return err
	}
	if generation != "" {
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		if runtime.GOOS == "linux" {
			binary = "/proc/self/exe"
		}
		running, err := os.Stat(binary)
		if err != nil {
			return err
		}
		expected, err := os.Stat(filepath.Join(filepath.Dir(selected), "execenv"))
		if err != nil || !os.SameFile(running, expected) {
			return errors.New("daemon and selected host configuration belong to different releases")
		}
	}
	cfg, err := Load(selected)
	if err != nil {
		return err
	}
	cfg.generation = generation
	cfg.maintenance, err = hostplatform.ReadMaintenance(configPath)
	if err != nil {
		return err
	}
	if cfg.maintenance.Generation != "" && cfg.maintenance.Generation != generation {
		return errors.New("host release activation is incomplete, recover with execenvctl upgrade")
	}
	return Run(ctx, cfg, nil)
}

func newAdapter(cfg Config) (execenv.Host, error) {
	switch cfg.Adapter {
	case adapterMemory:
		return memory.New(memory.Config{
			Images:   cfg.imageIDs(),
			Capacity: cfg.totals(),
			Defaults: cfg.GrantDefaults.contract(),
			GrantMax: cfg.GrantMax.contract(),
		})
	case adapterIsolated:
		if cfg.WorkDir == "" {
			return nil, execenv.Error("adapter", execenv.ErrInvalid)
		}
		return isolated.New(cfg.isolatedConfig())
	default:
		return nil, execenv.Error("adapter", execenv.ErrInvalid)
	}
}

func (cfg Config) isolatedConfig() isolated.Config {
	images := make([]isolated.Image, 0, len(cfg.Images))
	for _, image := range cfg.Images {
		images = append(images, isolated.Image{
			ID:     execenv.Image(image.ID),
			Kernel: image.Kernel,
			Rootfs: image.Rootfs,
			Hash:   image.Hash,
		})
	}
	return isolated.Config{
		SnapshotBytes:      cfg.SnapshotBytes,
		SeedStagingBytes:   cfg.SeedStagingBytes,
		SeedStagingEntries: cfg.SeedStagingEntries,
		Images:             images,
		Capacity:           cfg.totals(),
		Defaults:           cfg.GrantDefaults.contract(),
		GrantMax:           cfg.GrantMax.contract(),
		WorkDir:            cfg.WorkDir,
		Device:             cfg.Device,
		Runtime:            cfg.Runtime,
		Supervisor:         cfg.Supervisor,
		Mkfs:               cfg.Mkfs,
		JailUIDBase:        cfg.JailUIDBase,
		Shapes:             append([]isolated.Shape(nil), cfg.Shapes...),
		Allow:              append([]string(nil), cfg.Allow...),
	}
}
