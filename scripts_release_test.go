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

func TestReleaseSignsOnlyTheAcceptedDisk(t *testing.T) {
	for _, limit := range []int{32, 1024} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			dir := t.TempDir()
			commit := strings.Repeat("a", 40)
			disk := strings.Repeat("abc", 32)
			const name = "rootfs-default.ext4"
			for _, kernel := range []string{"vmlinux-default", "vmlinux"} {
				releaseFixture(t, dir, kernel, "kernel")
			}
			releaseFixture(t, dir, "execenv", "agent")
			releaseFixture(t, dir, "index.json", `{"kernel":"vmlinux","images":[]}`)
			releaseFixture(t, dir, name, disk)
			releaseFixture(t, dir, "default.provenance.json", fmt.Sprintf(
				`{"image":"default","commit":"%s","kernel_sha256":"%s","agent_sha256":"%s"}`,
				commit, releaseHash("kernel"), releaseHash("agent")))
			check := func(task string, success bool) {
				t.Helper()
				args := []string{task, dir, "--id", "default", "--default"}
				cmd := exec.Command("scripts/release-evidence", args...)
				cmd.Env = append(os.Environ(), "GITHUB_SHA="+commit)
				out, err := cmd.CombinedOutput()
				if (err == nil) != success || regexp.MustCompile("[a-f0-9]{64}").Match(out) {
					t.Fatalf("%s: %v, want success %t", task, err, success)
				}
			}
			check("seal", true)
			check("verify-disk", true)
			check("capacity", false) // no acceptance receipt yet
			releaseFixture(t, dir, name, strings.ToUpper(disk))
			check("verify-disk", false)
			check("accepted", false)
			releaseFixture(t, dir, name, disk)
			releaseFixture(t, dir, "vmlinux-default", "wrong")
			check("accepted", false)
			releaseFixture(t, dir, "vmlinux-default", "kernel")
			check("accepted", true)
			cmd := exec.Command("scripts/pin-image", "--dir", dir, "--id", "default",
				"--kernel", filepath.Join(dir, "vmlinux"), "--rootfs", filepath.Join(dir, name))
			cmd.Env = append(os.Environ(), fmt.Sprintf("EXECENV_RELEASE_ASSET_LIMIT=%d", limit))
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
			sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
			if err != nil || !strings.Contains(string(sums), "default.acceptance.json") {
				t.Fatalf("unsigned hardware record: %v", err)
			}
			check("verify-assets", true)
			releaseFixture(t, dir, "execenv", "wrong")
			check("verify-assets", false)
			releaseFixture(t, dir, "execenv", "agent")
			asset := name
			if limit < len(disk) {
				// Verification must use the actual published parts, ignoring
				// the unshipped input file even when it is still on disk.
				releaseFixture(t, dir, name, "unused")
				check("verify-assets", true)
				asset = "rootfs-default." + releaseHash("kernel"+disk) + ".part-00001"
			}
			saved, err := os.ReadFile(filepath.Join(dir, asset))
			if err != nil {
				t.Fatal(err)
			}
			releaseFixture(t, dir, asset, strings.Repeat("x", len(saved)))
			check("verify-assets", false)
			releaseFixture(t, dir, asset, string(saved))
			releaseFixture(t, dir, "default.acceptance.json", "{}")
			check("verify-assets", false)
		})
	}
}

func TestReleaseStoragePreflight(t *testing.T) {
	dir := t.TempDir()
	// Simulate runner capacity without constructing a large file or relying
	// on the developer's remaining free space.
	const harness = `import runpy, sys, shutil, types
free = int(sys.argv[1])
shutil.disk_usage = lambda _: types.SimpleNamespace(free=free)
sys.argv = sys.argv[2:]
runpy.run_path(sys.argv[0], run_name="__main__")`
	run := func(free int64, want bool, args ...string) {
		t.Helper()
		cmd := exec.Command("python3", append([]string{"-c", harness, fmt.Sprint(free)}, args...)...)
		cmd.Env = append(os.Environ(), "EXECENV_RELEASE_ASSET_LIMIT=32")
		output, err := cmd.CombinedOutput()
		if (err == nil) != want || (!want && !strings.Contains(string(output), "larger Linux runner")) {
			t.Fatalf("capacity check: %v, want success %t", err, want)
		}
	}
	releaseFixture(t, dir, "default.acceptance.json", `{"image":"default","rootfs_bytes":2147483648}`)
	run(4<<30, false, "scripts/release-evidence", "capacity", dir, "--default")
	run(5<<30, true, "scripts/release-evidence", "capacity", dir, "--default")
	run(3<<30, false, "scripts/release-evidence", "capacity", dir, "--image-bytes", "1073741824")
	run(4<<30, true, "scripts/release-evidence", "capacity", dir, "--image-bytes", "1073741824")
	releaseFixture(t, dir, "vmlinux", "kernel")
	releaseFixture(t, dir, "rootfs-go.ext4", strings.Repeat("x", 100))
	releaseFixture(t, dir, "rootfs-java.ext4", strings.Repeat("y", 100))
	run(199, false, "scripts/catalog-release", "assemble", dir)
	if parts, err := filepath.Glob(filepath.Join(dir, "*.part-*")); err != nil || len(parts) != 0 {
		t.Fatal("started splitting before checking aggregate storage")
	}
	run(200, true, "scripts/catalog-release", "assemble", dir)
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
