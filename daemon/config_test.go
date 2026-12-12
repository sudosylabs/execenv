package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/isolated"
)

func TestLoadMissingFile(t *testing.T) {
	t.Parallel()
	_, err := Load(filepath.Join(t.TempDir(), "missing.json"))
	if err == nil {
		t.Fatal("Load() missing file = nil")
	}
}

func TestLoadRejectsEmptyRequiredFields(t *testing.T) {
	t.Parallel()
	_, err := Load(writeConfig(t, `{"listen":"127.0.0.1:0"}`))
	if err == nil {
		t.Fatal("Load() incomplete config = nil")
	}
}

func TestLoadRejectsProductionMemory(t *testing.T) {
	t.Parallel()
	_, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:8443",
		"token": "secret",
		"security": "tls",
		"adapter": "memory",
		"tls_cert": "cert.pem",
		"tls_key": "key.pem",
		"images": [{"id": "default"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`))
	if err == nil {
		t.Fatal("Load() production memory = nil")
	}
}

func TestLoadAcceptsLocalMemory(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "memory",
		"images": [{"id": "default"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296},
		"network": "none"
	}`))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Listen != "127.0.0.1:0" || cfg.Capacity.CPUMillis != 2000 || cfg.totals().MemoryBytes != 1<<30 {
		t.Fatalf("Load() listen=%q capacity=%+v", cfg.Listen, cfg.Capacity)
	}
}

func TestLoadAcceptsMutualTLSWithoutToken(t *testing.T) {
	t.Parallel()
	_, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:8443",
		"security": "tls",
		"adapter": "isolated",
		"tls_cert": "cert.pem",
		"tls_key": "key.pem",
		"tls_client_ca": "client-ca.pem",
		"work_dir": "/tmp/execenv",
		"images": [],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
}

func TestLoadRejectsInsecureLocalWithoutToken(t *testing.T) {
	t.Parallel()
	_, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"security": "insecure_local",
		"adapter": "memory",
		"images": [],
		"capacity": {"cpu_millis": 1000, "memory_bytes": 536870912, "disk_bytes": 2147483648}
	}`))
	if !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("Load() error = %v, want ErrInvalid", err)
	}
}

func TestLoadDoesNotPutTokenInError(t *testing.T) {
	t.Parallel()
	_, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "super-secret-token",
		"security": "insecure_local",
		"adapter": "memory"
	}`))
	if err == nil {
		t.Fatal("Load() expected error")
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Fatal("error leaked token")
	}
}

func TestLoadIsolatedRejectsMalformedHash(t *testing.T) {
	t.Parallel()
	_, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"work_dir": "/tmp/execenv",
		"images": [{"id": "default", "kernel": "vmlinux", "rootfs": "rootfs.ext4", "hash": "nope"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`))
	if err == nil {
		t.Fatal("Load() isolated with short hash = nil")
	}
}

func TestLoadIsolatedRequiresImageHash(t *testing.T) {
	t.Parallel()
	_, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"work_dir": "/tmp/execenv",
		"images": [{"id": "default", "kernel": "vmlinux", "rootfs": "rootfs.ext4"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`))
	if err == nil {
		t.Fatal("Load() isolated without hash = nil")
	}
}

func TestLoadIsolatedRequiresWorkDir(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"images": [{"id": "default", "kernel": "vmlinux", "rootfs": "rootfs.ext4", "hash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	_, err = newAdapter(cfg)
	if !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("newAdapter() error = %v, want ErrInvalid", err)
	}
}

func TestLoadAcceptsIsolatedWithNoImages(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"work_dir": "/tmp/execenv",
		"images": [],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`))
	if err != nil {
		t.Fatalf("Load() empty catalog error = %v", err)
	}
	if len(cfg.Images) != 0 {
		t.Fatalf("Images = %v", cfg.Images)
	}
}

func TestLoadAllowlistRequiresDests(t *testing.T) {
	t.Parallel()
	_, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"work_dir": "/tmp/execenv",
		"images": [{"id": "default", "kernel": "vmlinux", "rootfs": "disk.ext4", "hash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296},
		"network": "allowlist"
	}`))
	if err == nil {
		t.Fatal("Load() allowlist without dests = nil")
	}
}

func TestLoadAcceptsRootfsKey(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"work_dir": "/tmp/execenv",
		"images": [{"id": "default", "kernel": "vmlinux", "rootfs": "disk.ext4", "hash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Images[0].Rootfs != "disk.ext4" {
		t.Fatalf("Rootfs = %q", cfg.Images[0].Rootfs)
	}
}

func TestConfiguredCatalogOmitsUnverifiedImage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	kernel := filepath.Join(dir, "vmlinux")
	rootfs := filepath.Join(dir, "disk.ext4")
	if err := os.WriteFile(kernel, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootfs, []byte("r"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := isolated.Digest(kernel, rootfs)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"work_dir": "`+dir+`",
		"images": [
			{"id": "default", "kernel": "`+kernel+`", "rootfs": "`+rootfs+`", "hash": "`+sum+`"},
			{"id": "missing", "kernel": "`+kernel+`", "rootfs": "`+filepath.Join(dir, "gone")+`", "hash": "`+sum+`"}
		],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	ids := isolated.VerifiedImages(cfg.isolatedConfig().Images)
	if len(ids) != 1 || ids[0] != "default" {
		t.Fatalf("verified images = %v", ids)
	}
}

func TestSaveRoundTripAllowAndResources(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "memory",
		"images": [{"id": "default"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Network = "allowlist"
	cfg.Allow = []string{"203.0.113.8"}
	cfg.Capacity = Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 40 << 30}
	cfg.CPUOvercommit = 2
	cfg.GrantMax = Resources{CPUMillis: 2000, MemoryBytes: 1 << 30, DiskBytes: 20 << 30}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.Token != "secret" || again.Capacity != cfg.Capacity || again.GrantMax != cfg.GrantMax || again.totals().CPUMillis != 8000 {
		t.Fatalf("round-trip = %+v", again)
	}
	if len(again.Allow) != 1 || again.Allow[0] != "203.0.113.8" || again.Network != "allowlist" {
		t.Fatalf("allow = %+v", again)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"path"`) {
		t.Fatalf("Save emitted path alias: %s", raw)
	}
}

func TestSaveRejectsInvalidLeavesFile(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "keep-me",
		"security": "insecure_local",
		"adapter": "memory",
		"images": [{"id": "default"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	err = Save(path, Config{Listen: "127.0.0.1:0", Token: "keep-me"})
	if err == nil {
		t.Fatal("Save() invalid = nil")
	}
	if strings.Contains(err.Error(), "keep-me") {
		t.Fatal("Save error leaked token")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("Save changed the file on invalid config")
	}
}

func TestLoadRequiresRootfs(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"work_dir": "/tmp/execenv",
		"images": [{"id": "default", "kernel": "vmlinux", "path": "disk.ext4", "hash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`)
	if _, err := Load(path); err == nil {
		t.Fatal("missing rootfs accepted")
	}
}

func TestSaveEmitsRootfsNotPath(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, `{
		"listen": "127.0.0.1:0",
		"token": "secret",
		"security": "insecure_local",
		"adapter": "isolated",
		"work_dir": "/tmp/execenv",
		"images": [{"id": "default", "kernel": "vmlinux", "rootfs": "disk.ext4", "hash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],
		"capacity": {"cpu_millis": 2000, "memory_bytes": 1073741824, "disk_bytes": 4294967296}
	}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, `"rootfs": "disk.ext4"`) || strings.Contains(text, `"path"`) {
		t.Fatalf("Save = %s", text)
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "host.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadReportsAdapterIsolation(t *testing.T) {
	t.Parallel()
	base := `"listen": "127.0.0.1:0", "token": "secret", "security": "insecure_local", "images": [], "capacity": {"cpu_millis": 1000, "memory_bytes": 536870912, "disk_bytes": 2147483648}`
	cases := []struct {
		name string
		body string
		ok   bool
		want execenv.Isolation
	}{
		{"isolated is vm", `"adapter": "isolated"`, true, execenv.IsolationVM},
		{"memory is none", `"adapter": "memory"`, true, execenv.IsolationNone},
		{"grant disk below minimum", `"adapter": "isolated", "grant_defaults": {"cpu_millis": 1000, "memory_bytes": 536870912, "disk_bytes": 1048576}`, false, ""},
		{"grant disk at minimum", `"adapter": "isolated", "grant_defaults": {"cpu_millis": 1000, "memory_bytes": 536870912, "disk_bytes": 67108864}`, true, execenv.IsolationVM},
		{"defaults above the maximum", `"adapter": "isolated", "grant_max": {"cpu_millis": 500}`, false, ""},
		{"negative overcommit", `"adapter": "isolated", "cpu_overcommit": -1`, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, "{"+base+", "+tc.body+"}"))
			if (err == nil) != tc.ok {
				t.Fatalf("Load() error = %v, want ok=%v", err, tc.ok)
			}
			if tc.ok && cfg.isolation() != tc.want {
				t.Fatalf("isolation = %q, want %q", cfg.isolation(), tc.want)
			}
		})
	}
}

func TestAdapterReportsVMIsolation(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeConfig(t, `{"listen": "127.0.0.1:0", "token": "secret", "security": "insecure_local",
		"adapter": "isolated", "work_dir": "`+t.TempDir()+`", "images": [], "capacity": {"cpu_millis": 1000, "memory_bytes": 536870912, "disk_bytes": 2147483648}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.isolation() != execenv.IsolationVM || cfg.isolatedConfig().WorkDir != cfg.WorkDir || !strings.Contains(cfg.redacted(), "isolation=vm") {
		t.Fatal("isolated configuration did not retain host identity")
	}
}

func TestLoadJailUIDBase(t *testing.T) {
	t.Parallel()
	base := `"listen": "127.0.0.1:0", "token": "secret", "security": "insecure_local", "adapter": "isolated", "images": [], "capacity": {"cpu_millis": 1000, "memory_bytes": 536870912, "disk_bytes": 2147483648}`
	for body, ok := range map[string]bool{
		`, "jail_uid_base": 3000000`:    true,
		`, "jail_uid_base": -1`:         false,
		`, "jail_uid_base": 2147483647`: false,
	} {
		if _, err := Load(writeConfig(t, "{"+base+body+"}")); (err == nil) != ok {
			t.Errorf("Load(%s) error = %v, want ok=%v", body, err, ok)
		}
	}
}

func TestConfiguredArtifactBudgets(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeConfig(t, `{
        "listen":"127.0.0.1:0","token":"secret","security":"insecure_local","adapter":"isolated",
        "capacity":{"cpu_millis":2000,"memory_bytes":1073741824,"disk_bytes":4294967296},
        "snapshot_bytes":456,"catalog_bytes":123
    }`))
	if err != nil || cfg.CatalogBytes != 123 || cfg.isolatedConfig().SnapshotBytes != 456 {
		t.Fatalf("budget loading: %v", err)
	}
	cfg.CatalogBytes = -1
	if err := cfg.validate(); err == nil {
		t.Error("accepted a negative catalog budget")
	}
	cfg.CatalogBytes, cfg.SnapshotBytes = 0, -1
	if err := cfg.validate(); err == nil {
		t.Error("accepted a negative snapshot budget")
	}
}
