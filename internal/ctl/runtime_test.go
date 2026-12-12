package ctl

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sudosylabs/execenv/daemon"
)

func TestManagedRuntimePairStagesBeforeActivation(t *testing.T) {
	newRuntime := versionScript(runtimeName, runtimeVersion)
	newJailer := versionScript(supervisorName, runtimeVersion)
	artifact := runtimeArtifacts[runtime.GOARCH]
	original := artifact
	t.Cleanup(func() { runtimeArtifacts[runtime.GOARCH] = original })
	asset := runtimeFixture(t, artifact.arch, newRuntime, newJailer)
	artifact.archive, artifact.runtime, artifact.supervisor = hashBytes(asset), hashBytes(newRuntime), hashBytes(newJailer)
	runtimeArtifacts[runtime.GOARCH] = artifact

	var corrupt atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if corrupt.Load() {
			_, _ = w.Write([]byte("bad archive"))
			return
		}
		_, _ = w.Write(asset)
	}))
	t.Cleanup(server.Close)
	oldBase := runtimeArchiveBase
	runtimeArchiveBase = server.URL
	t.Cleanup(func() { runtimeArchiveBase = oldBase })
	t.Setenv("PATH", "")

	for _, tc := range []struct {
		name       string
		offline    bool
		badArchive bool
	}{
		{name: "empty prefix"},
		{name: "failed staging", badArchive: true},
		{name: "offline", offline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOpts(t, t.TempDir())
			for _, path := range []string{opts.runtimePath(), opts.supervisorPath()} {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			// Exercise the runtime fetch with a separately supplied daemon.
			opts.Execenv = filepath.Join(t.TempDir(), "daemon")
			if err := os.Rename(opts.execenvPath(), opts.Execenv); err != nil {
				t.Fatal(err)
			}
			opts.NoFetch = tc.offline
			corrupt.Store(tc.badArchive)
			err := Bootstrap(opts, io.Discard)
			if tc.badArchive || tc.offline {
				if err == nil {
					t.Fatal("bootstrap succeeded without a verified pair")
				}
				if pairIn(filepath.Join(opts.binDir(), "execenv-runtime-"+runtimeVersion)).matches(artifact) {
					t.Fatal("failed staging left a pair behind")
				}
				if fileExists(opts.configPath()) {
					t.Fatal("configuration published despite failed staging")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			doc, err := daemon.Load(opts.configPath())
			if err != nil {
				t.Fatal(err)
			}
			pair := runtimePair{runtime: doc.Runtime, supervisor: doc.Supervisor}
			if !pair.matches(artifact) || checkExternalRuntime(pair) != nil {
				t.Fatal("configuration did not activate a verified pair")
			}
			opts.NoFetch = true
			if err := Bootstrap(opts, io.Discard); err != nil {
				t.Fatalf("repeat bootstrap needed a download: %v", err)
			}
		})
	}
}

func TestRuntimeReplacementRequiresDrainedHost(t *testing.T) {
	opts := testOpts(t, t.TempDir())
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	cfg, err := daemon.Load(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	artifact := runtimeArtifacts[runtime.GOARCH]
	before := artifact
	t.Cleanup(func() { runtimeArtifacts[runtime.GOARCH] = before })
	// The configured pair disappears, so bootstrap must switch to a staged one.
	for _, path := range []string{opts.runtimePath(), opts.supervisorPath()} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(opts.binDir(), "execenv-runtime-"+runtimeVersion)
	next := pairIn(dir)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, next.runtime, []byte("new runtime"), 0o755)
	mustWrite(t, next.supervisor, []byte("new supervisor"), 0o755)
	artifact.runtime, _ = fileSHA256(next.runtime)
	artifact.supervisor, _ = fileSHA256(next.supervisor)
	runtimeArtifacts[runtime.GOARCH] = artifact
	grant := filepath.Join(cfg.WorkDir, "grants", "saved")
	if err := os.MkdirAll(grant, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Bootstrap(opts, io.Discard); err == nil || !strings.Contains(err.Error(), "drain") {
		t.Fatalf("runtime switch with a recorded grant = %v", err)
	}
	again, err := daemon.Load(opts.configPath())
	if err != nil || again.Runtime != cfg.Runtime || again.Supervisor != cfg.Supervisor {
		t.Fatal("runtime switched before the host drained")
	}
}

func TestExternalRuntimeMustBePatchedAndPaired(t *testing.T) {
	opts := testOpts(t, t.TempDir())
	mustWrite(t, opts.runtimePath(), versionScript(runtimeName, "v1.16.1"), 0o755)
	if err := Bootstrap(opts, io.Discard); err == nil || !strings.Contains(err.Error(), "v1.16.1") {
		t.Fatalf("external version check = %v", err)
	}
	mustWrite(t, opts.runtimePath(), versionScript(runtimeName, runtimeVersion), 0o755)
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	cfg, err := daemon.Load(opts.configPath())
	if err != nil || cfg.Runtime != opts.runtimePath() || cfg.Supervisor != opts.supervisorPath() {
		t.Fatal("external pair was not retained")
	}
}

func versionScript(program, version string) []byte {
	return []byte("#!/bin/sh\necho " + program + " " + version + "\n")
}

func hashBytes(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func mustWrite(t *testing.T, path string, body []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, body, mode); err != nil {
		t.Fatal(err)
	}
}

func runtimeFixture(t *testing.T, arch string, fc, jailer []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	suffix := runtimeVersion + "-" + arch
	for name, body := range map[string][]byte{runtimeName: fc, supervisorName: jailer} {
		path := "release-" + suffix + "/" + name + "-" + suffix
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
