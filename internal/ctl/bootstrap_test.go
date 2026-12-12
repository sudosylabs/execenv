package ctl

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/internal/hostplatform"
	"github.com/sudosylabs/execenv/internal/testhost"
	"github.com/sudosylabs/execenv/memory"
	"github.com/sudosylabs/execenv/remote"
)

func TestBootstrapFailsClosedWithoutDevice(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := testOpts(t, root)
	opts.Device = filepath.Join(root, "no-kvm")

	var out bytes.Buffer
	err := Bootstrap(opts, &out)
	if err == nil {
		t.Fatal("Bootstrap() succeeded without an isolation device")
	}
	msg := err.Error()
	if !strings.Contains(msg, "isolation device") || !strings.Contains(msg, "no container fallback") {
		t.Fatalf("error = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(opts.Sysconf, "host.json")); !os.IsNotExist(statErr) {
		t.Fatal("wrote config before the device check")
	}
}

func TestBootstrapRequiresRuntimeAndSupervisor(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := testOpts(t, root)
	// Runtime is present; supervisor is not. NoFetch must not invent a container host.
	if err := os.Remove(filepath.Join(opts.Prefix, "bin", supervisorName)); err != nil {
		t.Fatal(err)
	}

	err := Bootstrap(opts, io.Discard)
	if err == nil {
		t.Fatal("Bootstrap() succeeded without the supervisor pair")
	}
	if !strings.Contains(err.Error(), "supervisor") {
		t.Fatalf("error = %v", err)
	}
}

func TestBootstrapWritesConfigWithoutLeakingSecrets(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := testOpts(t, root)

	var first bytes.Buffer
	if err := Bootstrap(opts, &first); err != nil {
		t.Fatalf("Bootstrap() error = %v", err)
	}
	stdout := first.String()
	cfg, err := daemon.Load(filepath.Join(opts.Sysconf, "host.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token == "" {
		t.Fatal("token missing from config")
	}
	if strings.Contains(stdout, cfg.Token) {
		t.Fatal("stdout printed the token")
	}
	if !strings.Contains(stdout, "token=written to config") {
		t.Fatalf("stdout = %q", stdout)
	}
	if !strings.Contains(stdout, "hash=none") {
		t.Fatalf("stdout claimed a hash: %q", stdout)
	}
	// The operator's capacity is written as given.
	if cfg.Adapter != "isolated" || cfg.Capacity != opts.Capacity {
		t.Fatalf("config = %+v", cfg)
	}
	if len(cfg.Images) != 0 {
		t.Fatalf("bootstrap installed images = %v", cfg.Images)
	}

	info, err := os.Stat(filepath.Join(opts.Sysconf, "host.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("host.json mode = %o", info.Mode().Perm())
	}

	firstToken := cfg.Token
	var second bytes.Buffer
	if err := Bootstrap(opts, &second); err != nil {
		t.Fatalf("second Bootstrap() error = %v", err)
	}
	again, err := daemon.Load(filepath.Join(opts.Sysconf, "host.json"))
	if err != nil {
		t.Fatal(err)
	}
	if again.Token != firstToken {
		t.Fatal("re-run rotated the token")
	}

	unit := filepath.Join(filepath.Dir(opts.Sysconf), "systemd", "system", "execenv.service")
	body, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `-config "`+filepath.Join(opts.Sysconf, "host.json")+`"`) {
		t.Fatalf("unit = %s", body)
	}
	if !strings.Contains(string(body), "KillMode=process") {
		t.Fatalf("unit does not contain process-group cleanup: %s", body)
	}
	if strings.Contains(string(body), firstToken) {
		t.Fatal("systemd unit contains the token")
	}
}

func TestBootstrapKeepsExistingImages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := testOpts(t, root)
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(opts.Sysconf, "host.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A later install ticket writes real disks. Re-run must not wipe them.
	injected := strings.Replace(string(raw), `"images": []`, `"images": [{"id":"python","kernel":"/k","rootfs":"/r","hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]`, 1)
	if err := os.WriteFile(path, []byte(injected), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Bootstrap(opts, &out); err != nil {
		t.Fatal(err)
	}
	cfg, err := daemon.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Images) != 1 || cfg.Images[0].ID != "python" {
		t.Fatalf("images = %+v", cfg.Images)
	}
	if strings.Contains(out.String(), cfg.Images[0].Hash) || strings.Contains(out.String(), cfg.Token) {
		t.Fatalf("stdout leaked hash or token: %q", out.String())
	}
	if !strings.Contains(out.String(), "hash=written to config") {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestBootstrapKeepsAllowAndResources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := testOpts(t, root)
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(opts.Sysconf, "host.json")
	cfg, err := daemon.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Network = "allowlist"
	cfg.Allow = []string{"203.0.113.8"}
	cfg.Capacity = daemon.Resources{CPUMillis: 2000, MemoryBytes: 1 << 31, DiskBytes: 40 << 30}
	if err := daemon.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	// A re-run without capacity flags keeps what the operator wrote.
	opts.Capacity = daemon.Resources{}
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	again, err := daemon.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.Token != cfg.Token {
		t.Fatal("re-run rotated the token")
	}
	if again.Network != "allowlist" || len(again.Allow) != 1 || again.Allow[0] != "203.0.113.8" {
		t.Fatalf("allow stripped: %+v", again)
	}
	if again.Capacity != cfg.Capacity {
		t.Fatalf("resources stripped: %+v", again)
	}
}

func TestBootstrapKeepsTLSOnRerun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := testOpts(t, root)
	opts.Insecure = false
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(opts.Sysconf, "host.json")
	first, err := daemon.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if first.Security != "tls" || first.TLSCert == "" {
		t.Fatalf("first config = %+v", first)
	}
	pemBytes, err := os.ReadFile(first.TLSCert)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("TLS cert PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(cert.DNSNames) != 1 || cert.DNSNames[0] != "execenv" {
		t.Fatalf("DNSNames = %v", cert.DNSNames)
	}
	if len(cert.IPAddresses) != 1 || !cert.IPAddresses[0].Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("IPAddresses = %v", cert.IPAddresses)
	}
	opts.Insecure = true
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	again, err := daemon.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if again.Security != "tls" || again.TLSCert != first.TLSCert || again.Token != first.Token {
		t.Fatalf("re-run dropped TLS or token: %+v", again)
	}
}

func testOpts(t *testing.T, root string) Options {
	t.Helper()
	bindir := filepath.Join(root, "usr", "local", "bin")
	if err := os.MkdirAll(bindir, 0o755); err != nil {
		t.Fatal(err)
	}
	manager := filepath.Join(root, "fixture-manager")
	mustWrite(t, manager, linuxAMD64ELF("initial manager"), 0o755)
	execenvBin := filepath.Join(bindir, "execenv")
	for _, name := range []string{"execenv", runtimeName, supervisorName, mkfsName} {
		body := []byte("#!/bin/sh\n")
		switch name {
		case "execenv":
			body = linuxAMD64ELF("bootstrap-fixture")
		case runtimeName, supervisorName:
			body = []byte("#!/bin/sh\necho " + name + " " + runtimeVersion + "\n")
		}
		if err := os.WriteFile(filepath.Join(bindir, name), body, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	device := filepath.Join(root, "kvm")
	if err := os.WriteFile(device, []byte{}, 0o666); err != nil {
		t.Fatal(err)
	}
	return Options{
		Prefix:   filepath.Join(root, "usr", "local"),
		Sysconf:  filepath.Join(root, "etc", "execenv"),
		State:    filepath.Join(root, "var", "lib", "execenv"),
		Device:   device,
		Listen:   "127.0.0.1:8443",
		Capacity: daemon.Resources{CPUMillis: 8000, MemoryBytes: 4 << 30, DiskBytes: 16 << 30},
		Execenv:  execenvBin,
		Manager:  manager,
		Mkfs:     filepath.Join(bindir, mkfsName),
		NoStart:  true,
		NoFetch:  true,
		Insecure: true,
		// Keep both service status checks and reloads off the host's systemd.
		UnitActive: func() bool { return false },
		Reload:     func() error { return nil },
		checkDevice: func(path string) error {
			_, err := os.Stat(path)
			return err
		},
		checkCgroups: func() error { return nil },
	}
}

func TestBootstrapCorruptConfigDoesNotLeakToken(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := testOpts(t, root)
	if err := os.MkdirAll(opts.Sysconf, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := "super-secret-token"
	bad := []byte(`{"token": "` + secret + `",`)
	if err := os.WriteFile(filepath.Join(opts.Sysconf, "host.json"), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	err := Bootstrap(opts, io.Discard)
	if err == nil {
		t.Fatal("Bootstrap() accepted corrupt config")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked token: %v", err)
	}
}

func TestBootstrapRequiresMkfs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	opts := testOpts(t, root)
	opts.Mkfs = filepath.Join(root, "no-mkfs")
	if err := Bootstrap(opts, io.Discard); err == nil || !strings.Contains(err.Error(), "mkfs.ext4") {
		t.Fatalf("Bootstrap() error = %v, want missing mkfs", err)
	}
}

func TestBootstrapQuotesSystemdPaths(t *testing.T) {
	opts := testOpts(t, filepath.Join(t.TempDir(), `execenv % "$HOME"`))
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(opts.unitPath())
	if err != nil {
		t.Fatal(err)
	}
	line := string(raw)
	if !strings.Contains(line, `ExecStart=":`) ||
		!strings.Contains(line, `execenv %% \"$HOME\"/`) ||
		!strings.Contains(line, `/bin/execenv" -config "`) {
		t.Fatalf("paths are not quoted in the unit:\n%s", line)
	}
}

func TestBootstrapKeepsCertificateOnlyMode(t *testing.T) {
	opts := testOpts(t, t.TempDir())
	opts.Insecure = false
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	cfg, err := daemon.Load(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	clientCert := selfSignedClientCertificate(t)
	cfg.Token = ""
	cfg.TLSClientCA = filepath.Join(opts.Sysconf, "client-ca.crt")
	mustWrite(t, cfg.TLSClientCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientCert.Certificate[0]}), 0o644)
	if err := daemon.Save(opts.configPath(), cfg); err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(cfg.TLSKey)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Bootstrap(opts, io.Discard); err != nil {
			t.Fatal(err)
		}
		next, err := daemon.Load(opts.configPath())
		if err != nil || next.Token != "" || next.TLSClientCA != cfg.TLSClientCA || next.Security != securityTLS {
			t.Fatal("bootstrap changed the configured certificate-only authentication")
		}
		nextKey, err := os.ReadFile(next.TLSKey)
		if err != nil || !bytes.Equal(key, nextKey) {
			t.Fatal("bootstrap changed TLS key material")
		}
	}
	installed, err := daemon.Load(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	verifyCertificateOnlyDaemon(t, installed, clientCert)
}

// The TLS fixture needs the production credential selection and remote
// wire, without a machine lock or real monitor and network recovery.
type certificateFixtureHost struct{ execenv.Host }

func (certificateFixtureHost) Capabilities() execenv.Capabilities {
	return execenv.Capabilities{Isolated: true}
}

func verifyCertificateOnlyDaemon(t *testing.T, cfg daemon.Config, cert tls.Certificate) {
	t.Helper()
	serverTLS, err := hostplatform.ServerTLS(cfg.TLSCert, cfg.TLSKey, cfg.TLSClientCA, cfg.Token != "")
	if err != nil {
		t.Fatal(err)
	}
	if serverTLS.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatal("server does not require client certificates")
	}
	host, err := testhost.New(t, memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() {
		done <- remote.Serve(ctx, ln, certificateFixtureHost{host}, remote.ServerConfig{
			Security: remote.SecurityTLS, TLS: serverTLS, Token: []byte(cfg.Token),
		})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("certificate-only listener: %v", err)
		}
	}()
	roots := x509.NewCertPool()
	pemBytes, err := os.ReadFile(cfg.TLSCert)
	if err != nil || !roots.AppendCertsFromPEM(pemBytes) {
		t.Fatal("invalid bootstrap TLS certificate")
	}
	rcfg := remote.Config{
		Address: ln.Addr().String(), Security: remote.SecurityTLS, Timeout: time.Second,
		TLS: &tls.Config{ServerName: "execenv", RootCAs: roots, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}},
	}
	// With no credential source, New refuses locally before dialing.
	// Offer a callback that responds to the server's certificate request
	// with an empty chain so this assertion exercises the TLS handshake.
	anonymous := rcfg
	anonymous.TLS = rcfg.TLS.Clone()
	anonymous.TLS.Certificates = nil
	var requested atomic.Bool
	anonymous.TLS.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		requested.Store(true)
		return &tls.Certificate{}, nil
	}
	if rejected, err := remote.New(anonymous); err == nil {
		_ = rejected.Close()
		t.Fatal("daemon accepted a connection without a verified client certificate")
	}
	if !requested.Load() {
		t.Fatal("anonymous client did not reach certificate authentication")
	}
	client, err := remote.New(rcfg)
	if err != nil {
		t.Fatalf("verified client failed authentication: %v", err)
	}
	defer client.Close()
	if _, err := client.Ready(ctx); err != nil {
		t.Fatal(err)
	}
}

func selfSignedClientCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	signed, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{signed}, PrivateKey: key}

}

func TestBootstrapFetchesVerifiedDaemon(t *testing.T) {
	for _, tc := range []struct {
		name         string
		offline      bool
		explicit     bool
		architecture uint16
		badChecksum  bool
		wantError    string
	}{
		{name: "fresh download"},
		{name: "bad checksum", badChecksum: true, wantError: "checksum mismatch"},
		{name: "wrong architecture", architecture: elfMachineARM, wantError: "amd64"},
		{name: "offline missing", offline: true, wantError: "--execenv"},
		{name: "offline explicit", offline: true, explicit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOpts(t, t.TempDir())
			body := linuxAMD64ELF("tagged-bootstrap")
			if tc.architecture != 0 {
				binary.LittleEndian.PutUint16(body[18:20], tc.architecture)
			}
			sum := hashBytes(body)
			if tc.badChecksum {
				sum = hashBytes(nil)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/execenv", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
			mux.HandleFunc("/SHA256SUMS", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, sum+"  execenv\n") })
			server := httptest.NewServer(mux)
			defer server.Close()
			opts.Execenv = ""
			opts.NoFetch, opts.ReleaseURL = tc.offline, server.URL
			if err := os.Remove(opts.execenvPath()); err != nil {
				t.Fatal(err)
			}
			if tc.explicit {
				opts.Execenv = filepath.Join(t.TempDir(), "operator-daemon")
				mustWrite(t, opts.Execenv, body, 0o600)
			}
			err := Bootstrap(opts, io.Discard)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || fileExists(opts.execenvPath()) {
					t.Fatalf("bootstrap failure = %v", err)
				}
				return
			}
			if err != nil || !executable(opts.execenvPath()) || !fileMatches(opts.execenvPath(), sum) {
				t.Fatalf("verified executable was not installed: %v", err)
			}
			server.Close()
			opts.Execenv = ""
			if err := Bootstrap(opts, io.Discard); err != nil {
				t.Fatalf("repeat bootstrap required the release fixture: %v", err)
			}
		})
	}
}

func TestBootstrapKeepsOperatorPathsAndBinding(t *testing.T) {
	t.Parallel()
	opts := testOpts(t, t.TempDir())
	opts.Insecure = false
	opts.Listen = "127.0.0.2:8444"
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	before, err := daemon.Load(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	before.OperatorSocket = filepath.Join(opts.Sysconf, "management.sock")
	before.WorkDir = filepath.Join(opts.State, "private-grants")
	if err := daemon.Save(opts.configPath(), before); err != nil {
		t.Fatal(err)
	}
	opts.Listen, opts.State, opts.Device, opts.Mkfs = "", "", "", ""
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	after, err := daemon.Load(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	if before.Listen != after.Listen || before.WorkDir != after.WorkDir || before.OperatorSocket != after.OperatorSocket ||
		before.Device != after.Device || before.Mkfs != after.Mkfs || before.Token != after.Token {
		t.Error("bootstrap silently changed an existing host setting")
	}
	opts.Listen = "127.0.0.3:8444"
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	if doc, err := daemon.Load(opts.configPath()); err != nil || doc.Listen != opts.Listen {
		t.Fatal("explicit listener change failed")
	}
	opts.State = t.TempDir()
	if err := Bootstrap(opts, nil); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("state change = %v", err)
	}
	opts.State = ""
	if err := os.Remove(before.TLSKey); err != nil {
		t.Fatal(err)
	}
	opts.Insecure = true
	if err := Bootstrap(opts, nil); err == nil || fileExists(before.TLSKey) {
		t.Fatal("bootstrap replaced missing TLS credentials")
	}
}

func TestMkfsPreflightAndStatusUseConfiguredFormatter(t *testing.T) {
	opts := testOpts(t, t.TempDir())
	t.Setenv("PATH", opts.binDir())
	opts.Mkfs = filepath.Join(opts.binDir(), "missing")
	if err := Bootstrap(opts, nil); err == nil {
		t.Fatal("bootstrap accepted a broken explicit formatter")
	}
	if _, err := os.Stat(opts.Sysconf); !os.IsNotExist(err) {
		t.Fatal("preflight wrote a lock or config directory")
	}
	opts.Mkfs = mkfsName
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	doc, err := daemon.Load(opts.configPath())
	if err != nil || doc.Mkfs != filepath.Join(opts.binDir(), mkfsName) {
		t.Fatal("configured command was not resolved on PATH")
	}
	doc.Mkfs = filepath.Join(opts.binDir(), "missing")
	if err := daemon.Save(opts.configPath(), doc); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Status(opts, &out); err != nil || !strings.Contains(out.String(), "mkfs=missing") {
		t.Fatalf("status ignored a broken configured formatter: %v, %s", err, out.String())
	}
}

func TestBootstrapSetupFailureCanRetryBeforeStartingTheUnit(t *testing.T) {
	opts := testOpts(t, t.TempDir())
	opts.NoStart = false
	t.Setenv("PATH", opts.binDir())
	mustWrite(t, filepath.Join(opts.binDir(), "systemctl"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	if err := os.MkdirAll(opts.unitPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Bootstrap(opts, nil); err == nil {
		t.Fatal("invalid unit destination accepted")
	}
	if err := opts.requireIdle(); err != nil {
		t.Fatal("incomplete bootstrap requires activation of a missing unit")
	}
	if err := os.Remove(opts.unitPath()); err != nil {
		t.Fatal(err)
	}
	if err := Bootstrap(opts, nil); err == nil || !strings.Contains(err.Error(), "daemon-reload") {
		t.Fatalf("fake supervisor failure: %v", err)
	}
	if err := Upgrade(opts, nil); err == nil || !strings.Contains(err.Error(), "daemon-reload") {
		t.Fatalf("replay did not retry unit registration: %v", err)
	}
}

func TestBootstrapKeepsLabSecurityUntilExplicitlyUpgraded(t *testing.T) {
	t.Parallel()
	opts := testOpts(t, t.TempDir())
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	opts.Insecure = false
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	lab, err := loadHost(opts.configPath())
	if err != nil || lab.Security != securityLocal {
		t.Fatal("omitted authentication option changed lab mode")
	}
	opts.EnableTLS = true
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadHost(opts.configPath())
	if err != nil || cfg.Security != securityTLS || cfg.Token != lab.Token {
		t.Fatal("explicit TLS enablement failed")
	}
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "external.crt"), filepath.Join(dir, "external.key")
	if err := os.Rename(cfg.TLSCert, cert); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cfg.TLSKey, key); err != nil {
		t.Fatal(err)
	}
	cfg.TLSCert, cfg.TLSKey = cert, key
	if err := daemon.Save(opts.configPath(), cfg); err != nil {
		t.Fatal(err)
	}
	opts.EnableTLS = false
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	after, err := loadHost(opts.configPath())
	if err != nil || after.TLSCert != cert || after.TLSKey != key {
		t.Fatal("bootstrap replaced external certificate paths")
	}
}

func TestFirstBootstrapVerifiesExistingDaemon(t *testing.T) {
	for _, tc := range []struct {
		name              string
		matches, explicit bool
	}{
		{"matching", true, false},
		{"mismatched", false, false},
		{"explicit front path", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOpts(t, t.TempDir())
			opts.NoFetch = false
			if !tc.explicit {
				opts.Execenv = ""
			}
			path := opts.execenvPath()
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := linuxAMD64ELF("another release")
			if tc.matches {
				want = original
			}
			manifest := checksumFile(map[string][]byte{execenvName: want})
			opts.ManifestSHA256 = hashBytes(manifest)
			var manifests, downloads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/SHA256SUMS":
					manifests.Add(1)
					_, _ = w.Write(manifest)
				case "/execenv":
					downloads.Add(1)
					_, _ = w.Write(want)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			opts.ReleaseURL = srv.URL
			err = Bootstrap(opts, io.Discard)
			if !tc.matches {
				if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "checksum") {
					t.Fatalf("unverified daemon: %v", err)
				}
				if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || !fileMatches(path, hashBytes(original)) || fileExists(opts.configPath()) {
					t.Fatal("mismatched daemon replaced or activated")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := opts.installedRelease(); err != nil || !fileMatches(path, hashBytes(want)) {
					t.Fatalf("matching daemon not selected: %v", err)
				}
			}
			if manifests.Load() != 1 || downloads.Load() != 0 {
				t.Fatalf("manifest requests %d, downloads %d", manifests.Load(), downloads.Load())
			}
		})
	}
}

func TestOfflineBootstrapValidatesInstalledDaemon(t *testing.T) {
	opts := testOpts(t, t.TempDir())
	opts.Execenv = ""
	path := opts.execenvPath()
	body := linuxAMD64ELF("local")
	binary.LittleEndian.PutUint16(body[18:20], elfMachineARM)
	mustWrite(t, path, body, 0755)
	err := Bootstrap(opts, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "offline") || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "amd64") {
		t.Fatalf("unsupported offline daemon: %v", err)
	}
	if !fileMatches(path, hashBytes(body)) || fileExists(opts.configPath()) {
		t.Fatal("failed bootstrap changed installation")
	}
	mustWrite(t, path, linuxAMD64ELF("local"), 0755)
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestBootstrapPreservesOperatorFiles(t *testing.T) {
	for _, which := range []string{"manager", "daemon", "manager symlink", "selector"} {
		t.Run(which, func(t *testing.T) {
			opts := testOpts(t, t.TempDir())
			path := filepath.Join(opts.binDir(), "execenvctl")
			body := linuxAMD64ELF("operator tool")
			switch which {
			case "daemon":
				path = opts.execenvPath()
				opts.Execenv = filepath.Join(t.TempDir(), "explicit")
				mustWrite(t, opts.Execenv, linuxAMD64ELF("local"), 0755)
			case "selector":
				if err := os.MkdirAll(opts.releaseDir(), 0755); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(opts.releaseDir(), "current")
			}
			if which == "manager symlink" {
				src := filepath.Join(t.TempDir(), "operator")
				mustWrite(t, src, body, 0755)
				if err := os.Symlink(src, path); err != nil {
					t.Fatal(err)
				}
			} else {
				mustWrite(t, path, body, 0755)
			}
			if err := Bootstrap(opts, io.Discard); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("expected refusal naming %q: %v", path, err)
			}
			if !fileMatches(path, hashBytes(body)) || fileExists(opts.configPath()) {
				t.Fatal("operator file replaced or configuration published")
			}
		})
	}
}

func TestBootstrapAcceptsRunningManagerAtInstallPath(t *testing.T) {
	opts := testOpts(t, t.TempDir())
	path := filepath.Join(opts.binDir(), "execenvctl")
	if err := os.Rename(opts.Manager, path); err != nil {
		t.Fatal(err)
	}
	opts.Manager = path
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := opts.installedRelease(); err != nil {
		t.Fatal(err)
	}
}
