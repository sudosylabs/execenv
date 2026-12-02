package ctl

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/isolated"
)

func TestMultipartInstallationKeepsCanonicalDigestAndRetries(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("release assembly needs Python")
	}
	dir := t.TempDir()
	kernel := filepath.Join(dir, "vmlinux")
	mustWrite(t, kernel, []byte("kernel"), 0o644)
	for i, name := range []string{"below", "exact", "above"} {
		data := bytes.Repeat([]byte{byte(i), byte(i + 1), byte(i + 2)}, 30)
		mustWrite(t, filepath.Join(dir, "rootfs-"+name+".ext4"), data[:63+i], 0o644)
	}
	cmd := exec.Command("../../scripts/assemble-release", dir)
	cmd.Env = append(os.Environ(), "EXECENV_RELEASE_ASSET_LIMIT=64")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("release assembly: %v\n%s", err, out)
	}
	actual, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	idx, err := parseIndex(actual)
	if err != nil {
		t.Fatal(err)
	}
	below, err := idx.lookup("below")
	if err != nil || len(below.Parts) != 0 || below.Rootfs == "" {
		t.Fatalf("63-byte image = %+v, %v", below, err)
	}
	for _, name := range []string{"exact", "above"} {
		item, err := idx.lookup(name)
		if err != nil || len(item.Parts) != 2 || item.Parts[0].Size != 63 || item.Rootfs != "" {
			t.Fatalf("%s image = %+v, %v", name, item, err)
		}
	}
	above, _ := idx.lookup("above")
	parts := above.Parts
	var mu sync.Mutex
	fault := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		mode := fault
		mu.Unlock()
		target := r.URL.Path == "/"+parts[1].Name
		switch {
		case mode == "missing" && target:
			http.NotFound(w, r)
		case mode == "corrupt" && target:
			_, _ = w.Write([]byte{100, 100})
		case mode == "reordered" && r.URL.Path == "/index.json":
			bad, err := parseIndex(actual)
			if err != nil {
				t.Error(err)
			}
			for i := range bad.Images {
				if bad.Images[i].ID == "above" {
					bad.Images[i].Parts[0], bad.Images[i].Parts[1] = bad.Images[i].Parts[1], bad.Images[i].Parts[0]
				}
			}
			_ = json.NewEncoder(w).Encode(bad)
		default:
			http.FileServer(http.Dir(dir)).ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	opts := testOpts(t, t.TempDir())
	opts.ReleaseURL = server.URL
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := Install(opts, "below", io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"missing", "corrupt", "reordered"} {
		mu.Lock()
		fault = mode
		mu.Unlock()
		if err := Install(opts, "above", io.Discard); err == nil {
			t.Fatalf("%s parts were installed", mode)
		}
		doc, err := daemon.Load(opts.configPath())
		if err != nil || len(doc.Images) != 1 || doc.Images[0].ID != "below" {
			t.Fatalf("%s parts changed installed config: %v", mode, err)
		}
		entries, err := os.ReadDir(filepath.Join(opts.State, "images"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("%s left stages after failure: %v, %v", mode, entries, err)
		}
	}
	mu.Lock()
	fault = ""
	mu.Unlock()
	if err := Install(opts, "above", io.Discard); err != nil {
		t.Fatal(err)
	}
	assertInstalledImage(t, opts, "above", above.Hash)
}

func TestInstallAssembledReleaseFixture(t *testing.T) {
	dir := os.Getenv("EXECENV_AUDIT_RELEASE_FIXTURE")
	if dir == "" {
		t.Skip("set EXECENV_AUDIT_RELEASE_FIXTURE to an assembled disk fixture")
	}
	id := os.Getenv("EXECENV_AUDIT_IMAGE_ID")
	if id == "" {
		id = "fixture"
	}
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	idx, err := parseIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	image, err := idx.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer server.Close()
	opts := testOpts(t, t.TempDir())
	opts.ReleaseURL = server.URL
	if err := Bootstrap(opts, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := Install(opts, id, io.Discard); err != nil {
		t.Fatal(err)
	}
	path := assertInstalledImage(t, opts, id, image.Hash)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s installed and canonical digest verified (%d logical bytes, %d ordered parts)", id, info.Size(), len(image.Parts))
}

func assertInstalledImage(t *testing.T, opts Options, id, want string) string {
	t.Helper()
	doc, err := daemon.Load(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range doc.Images {
		if item.ID == id {
			got, err := isolated.Digest(item.Kernel, item.Rootfs)
			if err != nil || got != want || item.Hash != want {
				t.Fatal("assembled image failed canonical digest verification")
			}
			return item.Rootfs
		}
	}
	t.Fatalf("installed image %s missing from config", id)
	return ""
}
