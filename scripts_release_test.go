package execenv_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func releaseFixture(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
		t.Fatal(err)
	}
}

func releaseHash(data string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

func TestProductionKernelRequiresMatchingReviewedPair(t *testing.T) {
	dir := t.TempDir()
	kernel := "synthetic kernel"
	releaseFixture(t, dir, "vmlinux", kernel)
	var config string
	for _, key := range strings.Fields("VIRTIO_BLK EXT4_FS DEVTMPFS TMPFS VSOCKETS VIRTIO_VSOCKETS CGROUPS UNIX98_PTYS CONNECTOR PROC_EVENTS VMGENID") {
		config += "CONFIG_" + key + "=y\n"
	}
	record := map[string]string{"version": "6.12.1", "source_url": "https://example.org/source/6.12.1", "kernel_sha256": releaseHash(kernel), "config_sha256": releaseHash(config)}
	check := func(want bool) {
		t.Helper()
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("scripts/release-evidence", "kernel", dir)
		cmd.Env = append(os.Environ(), "KERNEL_PROVENANCE_JSON="+string(raw))
		out, err := cmd.CombinedOutput()
		if (err == nil) != want || strings.Contains(string(out), record["kernel_sha256"]) {
			t.Fatalf("kernel verification: %v, want success %t", err, want)
		}
	}
	check(false)
	releaseFixture(t, dir, "kernel.config", config)
	check(true)
	record["kernel_sha256"] = releaseHash("other")
	check(false)
	record["kernel_sha256"] = releaseHash(kernel)
	disabled := strings.Replace(config, "CONFIG_PROC_EVENTS=y", "CONFIG_PROC_EVENTS=m", 1)
	releaseFixture(t, dir, "kernel.config", disabled)
	check(false)
	record["config_sha256"] = releaseHash(disabled)
	check(false)
}

func TestReleaseCapturesDistributionEvidenceWithoutLoggingDigests(t *testing.T) {
	dir := t.TempDir()
	releaseFixture(t, dir, "vmlinux", "kernel")
	releaseFixture(t, dir, "rootfs-go.ext4", strings.Repeat("x", 100))
	releaseFixture(t, dir, "go.spdx.json", "{}")
	releaseFixture(t, dir, "go.notices.tar.gz", "notices")
	releaseFixture(t, dir, "release.review.json", "review")
	cmd := exec.Command("scripts/assemble-release", dir)
	cmd.Env = append(os.Environ(), "EXECENV_RELEASE_ASSET_LIMIT=32")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile("[a-f0-9]{64}").Match(out) {
		t.Fatal("release log contained a catalog digest")
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go.spdx.json", "go.notices.tar.gz", "release.review.json", "index.json", ".part-00003"} {
		if !strings.Contains(string(sums), name) {
			t.Fatalf("missing integrity metadata for %s", name)
		}
	}
}

func TestReviewedSourcesBoundToCommitComponentsAndArchive(t *testing.T) {
	dir := t.TempDir()
	releaseFixture(t, dir, "curl", "#!/bin/sh\nprintf sources\n")
	record := map[string]any{"commit": strings.Repeat("1", 40), "reviewer": "fixture", "source_url": "https://example.org/sources/1", "source_sha256": releaseHash("sources"), "components": []string{"default"}}
	check := func(want bool) {
		t.Helper()
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("scripts/release-evidence", "review", dir, "--default")
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "GITHUB_SHA="+strings.Repeat("1", 40), "RELEASE_REVIEW_JSON="+string(raw))
		if err := cmd.Run(); (err == nil) != want {
			t.Fatalf("review: %v, want success %t", err, want)
		}
	}
	check(true)
	record["commit"] = strings.Repeat("2", 40)
	check(false)
	record["commit"] = strings.Repeat("1", 40)
	record["source_sha256"] = releaseHash("other")
	check(false)
	record["source_sha256"] = releaseHash("sources")
	record["components"] = []string{"fixture"}
	check(false)
}

func TestReleaseSnapshotsRegistryDigestBeforeBuild(t *testing.T) {
	dir := t.TempDir()
	script, err := filepath.Abs("scripts/release-evidence")
	if err != nil {
		t.Fatal(err)
	}
	pin := "golang@sha256:" + strings.Repeat("b", 64)
	releaseFixture(t, dir, "execenv", "agent")
	releaseFixture(t, dir, "vmlinux", "kernel")
	releaseFixture(t, dir, "recipe", "FROM golang:latest\nRUN true\n")
	releaseFixture(t, dir, "docker", `#!/bin/sh
if [ "$1" = pull ]; then exit 0; fi
printf '%s\n' '[{"RepoDigests":["`+pin+`"]}]'
`)
	cmd := exec.Command(script, "snapshot", dir, "--id", "go", "--recipe", "recipe")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "GITHUB_SHA="+strings.Repeat("a", 40))
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	df, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil || !strings.Contains(string(df), "FROM "+pin+"\nRUN true") {
		t.Fatalf("unpinned recipe or recipe body changed: %v", err)
	}
}

func TestReleaseActionsUseImmutableCommits(t *testing.T) {
	files, err := filepath.Glob(".github/workflows/*.yml")
	if err != nil || len(files) == 0 {
		t.Fatal("missing workflows")
	}
	pinned := regexp.MustCompile("^[a-zA-Z0-9_./-]+@[0-9a-f]{40}$")
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			_, uses, ok := strings.Cut(line, "uses: ")
			if !ok || strings.HasPrefix(uses, "./") {
				continue
			}
			if !pinned.MatchString(strings.Fields(uses)[0]) {
				t.Fatalf("%s has a mutable action reference", path)
			}
		}
	}
}
