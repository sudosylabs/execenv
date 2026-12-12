package ctl

import (
	"os"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
)

func TestResolveReleaseURLPrefersFlag(t *testing.T) {
	t.Parallel()
	got, err := resolveReleaseURL("https://mirror.example/assets/", "", "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://mirror.example/assets" {
		t.Fatalf("got %q", got)
	}
}

func TestResolveReleaseURLUsesEnv(t *testing.T) {
	t.Parallel()
	got, err := resolveReleaseURL("", "https://mirror.example/from-env", "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://mirror.example/from-env" {
		t.Fatalf("got %q", got)
	}
}

func TestResolveReleaseURLTaggedGitHub(t *testing.T) {
	t.Parallel()
	got, err := resolveReleaseURL("", "", "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if got != githubReleaseDownload+"/v1.2.3" {
		t.Fatalf("got %q", got)
	}
	if strings.Contains(got, "latest") {
		t.Fatal("tagged URL used latest")
	}
}

func TestResolveReleaseURLUnstampedRefusesGitHub(t *testing.T) {
	t.Parallel()
	_, err := resolveReleaseURL("", "", "")
	if err == nil {
		t.Fatal("unstamped fetch succeeded")
	}
	if !strings.Contains(err.Error(), "unstamped") || !strings.Contains(err.Error(), "--release-url") {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveReleaseURLDevTagRefusesGitHub(t *testing.T) {
	t.Parallel()
	_, err := resolveReleaseURL("", "", "dev")
	if err == nil {
		t.Fatal("dev tag fetch succeeded")
	}
}

func TestReleaseBaseUsesProcessTag(t *testing.T) {
	t.Setenv(releaseURLEnv, "")
	prev := execenv.Tag
	execenv.Tag = "v9.9.9"
	t.Cleanup(func() { execenv.Tag = prev })
	got, err := (Options{}).releaseBase()
	if err != nil {
		t.Fatal(err)
	}
	if got != githubReleaseDownload+"/v9.9.9" {
		t.Fatalf("got %q", got)
	}
}

func TestCatalogPartFailuresOmitDigestsAndURLs(t *testing.T) {
	t.Parallel()
	digest := hashBytes([]byte("expected"))
	part := IndexPart{Name: "rootfs-" + digest + ".part", Size: 1, SHA256: digest}
	for _, contents := range []map[string][]byte{{}, {part.Name: []byte("x")}} {
		srv := newReleaseServer(t, contents)
		err := appendPart(srv.URL, &strings.Builder{}, part)
		if err == nil || strings.Contains(err.Error(), digest) || strings.Contains(err.Error(), srv.URL) {
			t.Errorf("part diagnostic = %v", err)
		}
	}
}

func TestAuthenticateReleaseManifestAndIndex(t *testing.T) {
	opts := testOpts(t, t.TempDir())
	index := emptyIndexJSON()
	sums := checksumFile(map[string][]byte{"index.json": index})
	srv := newReleaseServer(t, map[string][]byte{checksumName: sums, "index.json": index})
	opts.ReleaseURL = srv.URL
	t.Setenv(manifestPinEnv, hashBytes([]byte("another manifest")))
	if err := List(opts, nil); err == nil || !strings.Contains(err.Error(), "pin") {
		t.Fatalf("untrusted channel = %v", err)
	}
	opts.ManifestSHA256 = hashBytes(sums)
	if err := List(opts, nil); err != nil {
		t.Fatal(err)
	}
	bad := newReleaseServer(t, map[string][]byte{checksumName: sums, "index.json": []byte("{}")})
	opts.ReleaseURL = bad.URL
	if err := List(opts, nil); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("untrusted index = %v", err)
	}
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	for _, action := range []func() error{
		func() error { return Install(opts, "fixture", nil) },
		func() error { return Upgrade(opts, nil) },
	} {
		if err := action(); err == nil || !strings.Contains(err.Error(), "checksum") {
			t.Fatalf("untrusted catalog = %v", err)
		}
	}
	opts = testOpts(t, t.TempDir())
	opts.ReleaseURL = srv.URL
	opts.NoFetch = false
	opts.Execenv = ""
	if err := os.Remove(opts.execenvPath()); err != nil {
		t.Fatal(err)
	}
	if err := Bootstrap(opts, nil); err == nil || !strings.Contains(err.Error(), "pin") {
		t.Fatalf("bootstrap ignored channel pin: %v", err)
	}
}

func TestRejectAmbiguousReleaseManifest(t *testing.T) {
	t.Parallel()
	digest := hashBytes(nil)
	for _, line := range []string{
		digest + "  execenv\n" + digest + "  execenv",
		digest + "  nested/execenv",
		strings.Repeat("x", 64) + "  execenv",
	} {
		if _, err := parseChecksums([]byte(line)); err == nil || strings.Contains(err.Error(), digest) {
			t.Fatalf("bad checksum diagnostic: %v", err)
		}
	}
}

func TestPinnedCatalogAuthenticatesIndividualAssets(t *testing.T) {
	t.Parallel()
	opts := testOpts(t, t.TempDir())
	if err := Bootstrap(opts, nil); err != nil {
		t.Fatal(err)
	}
	index := []byte(`{"kernel":"kernel","images":[{"id":"fixture","rootfs":"disk","hash":"` + hashBytes([]byte("ABCDEF")) + `"}]}`)
	sums := checksumFile(map[string][]byte{"index.json": index, "kernel": []byte("ABC"), "disk": []byte("DEF")})
	srv := newReleaseServer(t, map[string][]byte{"index.json": index, checksumName: sums, "kernel": []byte("AB"), "disk": []byte("CDEF")})
	opts.ReleaseURL = srv.URL
	opts.ManifestSHA256 = hashBytes(sums)
	if err := Install(opts, "fixture", nil); err == nil || !strings.Contains(err.Error(), "pinned manifest") {
		t.Fatalf("invalid asset boundaries: %v", err)
	}
	if got := installedIDs(opts); len(got) != 0 {
		t.Fatal("unverified catalog was selected")
	}
}
