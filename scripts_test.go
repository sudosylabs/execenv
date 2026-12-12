package execenv_test

import (
	"debug/elf"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/isolated"
)

func TestFirstLanguageRecipesExist(t *testing.T) {
	t.Parallel()
	wantFROM := map[string]string{
		"python": "FROM python:",
		"node":   "FROM node:",
		"go":     "FROM golang:",
		"java":   "FROM eclipse-temurin:",
	}
	for id, prefix := range wantFROM {
		recipe := filepath.Join("catalog", id, "recipe.json")
		if _, err := os.Stat(recipe); err != nil {
			t.Fatalf("%s: %v", recipe, err)
		}
		df := filepath.Join("catalog", id, "Dockerfile")
		body, err := os.ReadFile(df)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), prefix) {
			t.Fatalf("%s does not FROM official slim image: %s", df, body)
		}
		if strings.Contains(string(body), "execenv") {
			t.Fatalf("%s installs the agent; bake must inject it", df)
		}
	}
	if _, err := os.Stat(filepath.Join("catalog", "default", "recipe.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join("catalog", "default", "Dockerfile")); !os.IsNotExist(err) {
		t.Fatal("default must not have a Dockerfile; it uses the universal-class source")
	}
}

func TestAssembleReleaseWritesIndexAndChecksums(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	kernel := filepath.Join(dir, "vmlinux")
	rootfs := filepath.Join(dir, "rootfs-python.ext4")
	if err := os.WriteFile(kernel, []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootfs, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "execenv"), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join("scripts", "assemble-release"), dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("assemble-release: %v\n%s", err, out)
	}
	idx, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	sum, err := isolated.Digest(kernel, rootfs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(idx), `"id": "python"`) || !strings.Contains(string(idx), sum) {
		t.Fatalf("index = %s", idx)
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sums), "execenv") || !strings.Contains(string(sums), "index.json") {
		t.Fatalf("SHA256SUMS = %s", sums)
	}
}

func TestPinImageAppendsWithoutRewritingOtherHashes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	kernel := filepath.Join(dir, "vmlinux")
	python := filepath.Join(dir, "rootfs-python.ext4")
	if err := os.WriteFile(kernel, []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(python, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "execenv"), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join("scripts", "assemble-release"), dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("assemble-release: %v\n%s", err, out)
	}
	pythonHash, err := isolated.Digest(kernel, python)
	if err != nil {
		t.Fatal(err)
	}
	def := filepath.Join(dir, "rootfs-default.ext4")
	if err := os.WriteFile(def, []byte("default-disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	pin := exec.Command(filepath.Join("scripts", "pin-image"),
		"--dir", dir, "--id", "default", "--rootfs", def, "--kernel", kernel)
	if out, err := pin.CombinedOutput(); err != nil {
		t.Fatalf("pin-image: %v\n%s", err, out)
	}
	idx, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(idx)
	if !strings.Contains(text, pythonHash) || !strings.Contains(text, `"id": "default"`) {
		t.Fatalf("index = %s", text)
	}
	again := exec.Command(filepath.Join("scripts", "pin-image"),
		"--dir", dir, "--id", "default", "--rootfs", def, "--kernel", kernel)
	if out, err := again.CombinedOutput(); err != nil {
		t.Fatalf("pin-image again: %v\n%s", err, out)
	}
	other := filepath.Join(dir, "other.ext4")
	if err := os.WriteFile(other, []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := exec.Command(filepath.Join("scripts", "pin-image"),
		"--dir", dir, "--id", "default", "--rootfs", other, "--kernel", kernel)
	if err := bad.Run(); err == nil {
		t.Fatal("pin-image accepted a hash change")
	}
}

func TestExecenvDoesNotImportManager(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("go", "list", "-f", "{{ join .Imports \"\\n\" }}", "./cmd/execenv")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if strings.Contains(text, "github.com/spf13/cobra") {
		t.Fatal("execenv imports cobra")
	}
	if strings.Contains(text, "github.com/sudosylabs/execenv/internal/ctl") {
		t.Fatal("execenv imports the manager package")
	}
}

func TestCLIHasOnlyDaemonAndAgent(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(filepath.Join("cmd", "execenv", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, `"bake"`) || strings.Contains(text, "runBake") {
		t.Fatal("execenv CLI still has a bake command")
	}
	if strings.Contains(text, `"bootstrap"`) || strings.Contains(text, "runBootstrap") {
		t.Fatal("execenv CLI still has a bootstrap command")
	}
}

func TestBakeScriptIsCIOnlyAndFailsClosed(t *testing.T) {
	t.Parallel()
	script := filepath.Join("scripts", "bake")
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatal("scripts/bake is not executable")
	}
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if !strings.Contains(text, "mcr.microsoft.com/devcontainers/universal:linux") {
		t.Fatal("scripts/bake does not pin the universal-class source")
	}
	if strings.Contains(text, "execenv bake") {
		t.Fatal("scripts/bake still invokes an execenv bake command")
	}
	if !strings.Contains(text, "--platform linux/amd64") {
		t.Fatal("scripts/bake does not pin linux/amd64")
	}
	dir := t.TempDir()
	kernel := filepath.Join(dir, "k")
	agent := filepath.Join(dir, "a")
	if err := os.WriteFile(kernel, []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agent, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(script, "--out", filepath.Join(dir, "out"), "--kernel", kernel, "--agent", agent)
	cmd.Env = []string{"PATH=/nonexistent"}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("bake succeeded without docker")
	}
	if !strings.Contains(string(out), "docker or podman") {
		t.Fatalf("error = %s", out)
	}
}

func TestBakeRejectsDynamicAgent(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("readelf"); err != nil {
		t.Skip("bake requires readelf")
	}
	dir := t.TempDir()
	// An ELF64 header followed by a single PT_INTERP program header.
	const headerSize, programHeaderSize = 64, 56
	const interpreter = "/lib64/ld-linux-x86-64.so.2\x00"
	header := make([]byte, headerSize+programHeaderSize)
	copy(header, []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	binary.LittleEndian.PutUint16(header[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(header[18:], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(header[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint64(header[32:], headerSize)
	binary.LittleEndian.PutUint16(header[52:], headerSize)
	binary.LittleEndian.PutUint16(header[54:], programHeaderSize)
	binary.LittleEndian.PutUint16(header[56:], 1)
	programHeader := header[headerSize:]
	binary.LittleEndian.PutUint32(programHeader, uint32(elf.PT_INTERP))
	binary.LittleEndian.PutUint64(programHeader[8:], uint64(len(header)))
	binary.LittleEndian.PutUint64(programHeader[32:], uint64(len(interpreter)))
	binary.LittleEndian.PutUint64(programHeader[40:], uint64(len(interpreter)))
	agent := filepath.Join(dir, "agent")
	if err := os.WriteFile(agent, append(header, interpreter...), 0o644); err != nil {
		t.Fatal(err)
	}
	// A stub satisfies the tool lookup. A rejected bake never runs it.
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, "out")
	cmd := exec.Command("scripts/bake", "--out", outDir, "--kernel", agent, "--agent", agent)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "agent must be statically linked (build with CGO_ENABLED=0)") {
		t.Fatalf("bake error = %v, output = %s", err, out)
	}
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Fatalf("bake created output for a dynamic agent, stat error = %v", err)
	}
}

func TestGuestInitStartsAgentWithoutNetwork(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(filepath.Join("scripts", "guest.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if !strings.Contains(text, execenv.GuestHome) || !strings.Contains(text, "guest-init") || !strings.Contains(text, "-contain-workload") {
		t.Fatal("guest init does not start the contained agent with a child reaper")
	}
	if !strings.Contains(text, "mount -t cgroup2") || !strings.Contains(text, "|| exit 1") {
		t.Fatal("guest init does not require the kernel workload hierarchy")
	}
	if !strings.Contains(text, execenv.GuestBin) {
		t.Fatal("guest init does not exec the installed binary")
	}
	if strings.Contains(text, "apk ") || strings.Contains(text, "apt") || strings.Contains(text, "curl ") {
		t.Fatal("guest init reaches the network")
	}
}

func TestGuestInitPutsWorkspaceAndHomeOnWritableDisk(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(filepath.Join("scripts", "guest.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, "tmpfs /workspace") || strings.Contains(text, "HOME="+execenv.GuestWorkspace+"\n") {
		t.Fatal("workspace is still memory-backed or doubles as HOME")
	}
	// The grant's disk is mounted only after the start message, by init,
	// so a saved template has never seen one.
	if strings.Contains(text, "/dev/vdb") {
		t.Fatal("the first stage mounts the grant's disk before the start message")
	}
	init, err := os.ReadFile(filepath.Join("internal", "workload", "init_linux.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(init), `"/dev/vdb"`) || !strings.Contains(string(init), `"ext4"`) || !strings.Contains(string(init), "execenv.GuestWorkspace") {
		t.Fatal("guest init does not mount the per-grant writable disk under the workspace")
	}
	if !strings.Contains(text, "export HOME="+execenv.GuestHome) || !strings.Contains(text, "-scratch "+execenv.GuestHome) {
		t.Fatal("scratch HOME is not outside the workspace")
	}
	if !strings.Contains(text, "-home "+execenv.GuestWorkspace) {
		t.Fatal("workspace is not the projected tree")
	}
}

func TestCatalogHashIsKernelThenRootfs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	kernel := filepath.Join(dir, "vmlinux")
	rootfs := filepath.Join(dir, "rootfs.ext4")
	if err := os.WriteFile(kernel, []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootfs, []byte("disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := isolated.Digest(kernel, rootfs)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "cat -- \"$1\" \"$2\" | sha256sum | awk '{print $1}'", "hash", kernel, rootfs)
	out, err := cmd.Output()
	if err != nil {
		t.Skip("sha256sum not available")
	}
	if strings.TrimSpace(string(out)) != sum {
		t.Fatalf("script hash = %q, isolated.Digest = %q", strings.TrimSpace(string(out)), sum)
	}
}

func TestDaemonDoesNotImportBake(t *testing.T) {
	t.Parallel()
	err := filepath.Walk("daemon", func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(body)
		if strings.Contains(text, "/bake") || strings.Contains(text, "docker") || strings.Contains(text, "podman") {
			t.Fatalf("%s mentions bake or a container client", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestShellBootstrapIsRetired(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat(filepath.Join("scripts", "bootstrap")); !os.IsNotExist(err) {
		t.Fatal("scripts/bootstrap still exists; host install is execenvctl")
	}
	body, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "scripts/bootstrap") {
		t.Fatal("Makefile still invokes the shell installer")
	}
	if !strings.Contains(string(body), "execenvctl bootstrap") {
		t.Fatal("Makefile does not point operators at execenvctl")
	}
}

func TestCheckKernelConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	full := strings.Join([]string{
		"CONFIG_VIRTIO_BLK=y", "CONFIG_EXT4_FS=y", "CONFIG_DEVTMPFS=y", "CONFIG_TMPFS=y",
		"CONFIG_VSOCKETS=y", "CONFIG_VIRTIO_VSOCKETS=y", "CONFIG_CGROUPS=y", "CONFIG_UNIX98_PTYS=y", "CONFIG_CONNECTOR=y", "CONFIG_PROC_EVENTS=y",
		"CONFIG_FANOTIFY=y", "CONFIG_MEMORY_BALLOON=y", "CONFIG_VIRTIO_BALLOON=y",
		"CONFIG_PAGE_REPORTING=y", "CONFIG_BALLOON_COMPACTION=y", "CONFIG_VMGENID=y", "CONFIG_HW_RANDOM_VIRTIO=y",
	}, "\n") + "\n"
	run := func(body string) (string, error) {
		path := filepath.Join(dir, "config")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(filepath.Join("scripts", "check-kernel-config"), path).CombinedOutput()
		return string(out), err
	}
	if out, err := run(full); err != nil || strings.Contains(out, "warning") {
		t.Fatalf("complete config: %v\n%s", err, out)
	}
	out, err := run(strings.Replace(full, "CONFIG_PAGE_REPORTING=y", "# CONFIG_PAGE_REPORTING is not set", 1))
	if err != nil || !strings.Contains(out, "warning  PAGE_REPORTING") {
		t.Fatalf("missing page reporting should warn only: %v\n%s", err, out)
	}
	out, err = run(strings.Replace(full, "CONFIG_VIRTIO_BLK=y", "CONFIG_VIRTIO_BLK=m", 1))
	if err == nil || !strings.Contains(out, "MISSING  VIRTIO_BLK") {
		t.Fatalf("modular block driver should fail: %v\n%s", err, out)
	}
	out, err = run(strings.Replace(full, "CONFIG_VMGENID=y", "# CONFIG_VMGENID is not set", 1))
	if err == nil || !strings.Contains(out, "MISSING  VMGENID") {
		t.Fatalf("missing generation id should fail: %v\n%s", err, out)
	}
	out, err = run(strings.Replace(full, "CONFIG_PROC_EVENTS=y", "# CONFIG_PROC_EVENTS is not set", 1))
	if err == nil || !strings.Contains(out, "MISSING  PROC_EVENTS") {
		t.Fatalf("missing process events should fail: %v\n%s", err, out)
	}
}

func TestReleaseAssetUploadResumesAndRefusesChangedBytes(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("release publication fixture requires jq")
	}
	root := t.TempDir()
	local, remote := filepath.Join(root, "local"), filepath.Join(root, "remote")
	for _, dir := range []string{local, remote} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub := `#!/bin/sh
set -eu
[ "$1" = release ]
case $2 in
view)
    if [ -f "$FAKE_RELEASE/asset" ]; then
        printf '%s\n' '{"assets":[{"name":"asset"}]}'
    else
        printf '%s\n' '{"assets":[]}'
    fi
    ;;
upload)
    test ! -f "$FAKE_RELEASE/asset"
    cp "$4" "$FAKE_RELEASE/asset"
    ;;
download)
    [ "$5" = asset ]
    cp "$FAKE_RELEASE/asset" "$7/asset"
    ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "gh"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	asset := filepath.Join(local, "asset")
	if err := os.WriteFile(asset, []byte("verified artifact"), 0o644); err != nil {
		t.Fatal(err)
	}
	upload := func() ([]byte, error) {
		cmd := exec.Command("sh", filepath.Join("scripts", "upload-release-assets"), "v-test", asset)
		cmd.Env = append(os.Environ(), "PATH="+root+":"+os.Getenv("PATH"), "FAKE_RELEASE="+remote)
		return cmd.CombinedOutput()
	}
	for range 2 {
		if out, err := upload(); err != nil {
			t.Fatalf("release asset upload fixture: %v\n%s", err, out)
		}
	}
	if err := os.WriteFile(asset, []byte("different artifact"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := upload(); err == nil {
		t.Fatal("retry replaced an existing release asset")
	}
	if got, err := os.ReadFile(filepath.Join(remote, "asset")); err != nil || string(got) != "verified artifact" {
		t.Fatal("published local fixture changed")
	}
}

// Exercise only the wrapper's control flow. Every network command is a
// fixture, and the private PATH cannot find a real unshare or ip binary.
func TestNetworkProofRequiresPrivateNamespaceAndStableForwarding(t *testing.T) {
	for _, tc := range []struct {
		name, inner, after, code string
		wantStatus               int
	}{
		{"success", "private", "0", "0", 0},
		{"same namespace", "host", "0", "0", 1},
		{"forwarding changed", "private", "1", "0", 1},
		{"test failed", "private", "0", "7", 7},
		{"failed and changed", "private", "1", "7", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			commands := map[string]string{
				"cat":      `if [ -f "$MARK" ]; then echo "$AFTER"; else echo 0; fi`,
				"readlink": `echo "${CURRENT:-host}"`,
				"unshare": `test "$1 $2 $3 $4" = "--mount --net -- sh" || exit 99
shift 4
export CURRENT="$INNER"
exec /bin/sh "$@"`,
				"ip": `test "$CURRENT" = private || exit 98
test "$*" = "link set lo up" || exit 97`,
				"proof": `test "$1" = "argument with spaces" || exit 96
: >"$MARK"
exit "$CODE"`,
			}
			for name, body := range commands {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			mark := filepath.Join(dir, "called")
			cmd := exec.Command("/bin/sh", "scripts/test-in-netns", "proof", "argument with spaces")
			cmd.Env = []string{"PATH=" + dir, "MARK=" + mark, "INNER=" + tc.inner, "AFTER=" + tc.after, "CODE=" + tc.code}
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.wantStatus {
				t.Fatalf("wrapper status: %v, output %s", err, out)
			}
			if _, err := os.Stat(mark); (err == nil) != (tc.inner != "host") {
				t.Fatal("wrong namespace used for test execution")
			}
		})
	}
}
