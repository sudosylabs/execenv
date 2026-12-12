package ctl

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sudosylabs/execenv/daemon"
	"github.com/sudosylabs/execenv/internal/hostplatform"
)

func releaseFixture(t *testing.T, opts Options) Options {
	t.Helper()
	index := fmt.Sprintf(`{"kernel":"kernel","images":[{"id":"fixture","rootfs":"disk","hash":%q}]}`, hashBytes([]byte("next kernelnext disk")))
	files := map[string][]byte{
		"index.json": []byte(index),
		"execenv":    linuxAMD64ELF("next daemon"), "execenvctl": linuxAMD64ELF("next manager"),
		"kernel": []byte("next kernel"), "disk": []byte("next disk"),
	}
	files[checksumName] = checksumFile(files)
	opts.ReleaseURL = newReleaseServer(t, files).URL
	return opts
}

func checkRelease(t *testing.T, opts Options, next bool) {
	t.Helper()
	wantDaemon, wantManager, disk := "bootstrap-fixture", "initial manager", "rootfs-bytes"
	if next {
		wantDaemon, wantManager, disk = "next daemon", "next manager", "next disk"
	}
	doc, err := loadHost(opts.configPath())
	if err != nil || len(doc.Images) != 1 {
		t.Fatalf("invalid release config: %v", err)
	}
	for path, want := range map[string][]byte{
		opts.execenvPath():                         linuxAMD64ELF(wantDaemon),
		filepath.Join(opts.binDir(), "execenvctl"): linuxAMD64ELF(wantManager),
		doc.Images[0].Rootfs:                       []byte(disk),
	} {
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("inconsistent %s: %v", filepath.Base(path), err)
		}
	}
}

func TestInterruptedPublicationReplaysEveryBoundary(t *testing.T) {
	for _, step := range []string{"intent", "previous", "current", "activated", "confirmed"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			opts := releaseFixture(t, bootstrappedWithFixture(t, t.TempDir()))
			fault := errors.New("interrupted publication")
			opts.afterPublish = func(at string) error {
				if at == step {
					return fault
				}
				return nil
			}
			if err := Upgrade(opts, nil); !errors.Is(err, fault) {
				t.Fatalf("missing fault: %v", err)
			}
			checkRelease(t, opts, step == "current" || step == "activated" || step == "confirmed")
			if opts.requireIdle() == nil {
				t.Fatal("interruption lost recovery state")
			}
			if err := Undrain(opts, nil); err == nil {
				t.Fatal("undrain bypassed pending publication")
			}
			opts.afterPublish = nil
			opts.ReleaseURL = "invalid://replay-must-use-local-files"
			if err := Upgrade(opts, nil); err != nil {
				t.Fatal(err)
			}
			checkRelease(t, opts, true)
			if err := opts.requireIdle(); err != nil {
				t.Fatal(err)
			}
			if err := Rollback(opts, nil); err != nil {
				t.Fatal(err)
			}
			checkRelease(t, opts, false)
		})
	}
}

func TestUpgradeRejectsAnUnacknowledgedRestart(t *testing.T) {
	opts := releaseFixture(t, bootstrappedWithFixture(t, t.TempDir()))
	host := liveDaemon(t, opts)
	opts.UnitActive = func() bool { return true }
	opts.readyTimeout = 100 * time.Millisecond
	opts.Reload = func() error { assertMaintenance(t, opts, host); return nil }
	if err := Upgrade(opts, nil); err == nil {
		t.Fatal("accepted a stale daemon that never acknowledged the new release")
	}
	m, err := hostplatform.ReadMaintenance(opts.configPath())
	if err != nil || m.Generation == "" || m.Phase != hostplatform.Publishing {
		t.Fatalf("missing activation record: %v", err)
	}
	assertMaintenance(t, opts, host)
}

func TestCatalogSavePreservesCurrentSelector(t *testing.T) {
	opts := releaseFixture(t, bootstrappedWithFixture(t, t.TempDir()))
	if err := Upgrade(opts, nil); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadHost(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Listen = "127.0.0.1:8555"
	if err := daemon.Save(opts.configPath(), cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Readlink(opts.configPath()); err != nil {
		t.Fatal("save detached the selected host configuration")
	}
	if err := Rollback(opts, nil); err != nil {
		t.Fatal(err)
	}
	before, err := loadHost(opts.configPath())
	if err != nil || before.Listen == cfg.Listen {
		t.Fatal("catalog update modified the retained generation")
	}
}

func TestRollbackReversesAnInterruptedActivation(t *testing.T) {
	for _, step := range []string{"intent", "previous", "current"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			opts := releaseFixture(t, bootstrappedWithFixture(t, t.TempDir()))
			fault := errors.New("stop")
			opts.afterPublish = func(at string) error {
				if at == step {
					return fault
				}
				return nil
			}
			if err := Upgrade(opts, nil); !errors.Is(err, fault) {
				t.Fatalf("missing fault: %v", err)
			}
			opts.afterPublish = nil
			if err := Rollback(opts, nil); err != nil {
				t.Fatal(err)
			}
			checkRelease(t, opts, false)
			if err := opts.requireIdle(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUpgradeRequiresManagedInstallation(t *testing.T) {
	t.Parallel()
	opts := bootstrappedWithFixture(t, t.TempDir())
	path := opts.configPath()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, data, 0600)
	if err := Upgrade(opts, nil); err == nil || !strings.Contains(err.Error(), "unsupported installation layout") {
		t.Fatalf("upgrade: %v", err)
	}
	var status bytes.Buffer
	if err := Status(opts, &status); err != nil || !strings.Contains(status.String(), "generation=invalid") {
		t.Fatalf("status: %v %s", err, status.String())
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatal("configuration replaced")
	}
}

func TestUpgradeLeavesUnownedCatalogAlone(t *testing.T) {
	t.Parallel()
	opts := releaseFixture(t, bootstrappedWithFixture(t, t.TempDir()))
	doc, err := loadHost(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(filepath.Dir(doc.Images[0].Rootfs), ownershipFile)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := Upgrade(opts, nil); err != nil {
		t.Fatal(err)
	}
	if err := Rollback(opts, nil); err != nil {
		t.Fatal(err)
	}
	checkRelease(t, opts, false)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ownership changed: %v", err)
	}
}

func TestInstallationLayoutDiagnostics(t *testing.T) {
	for _, scenario := range []string{"none", "valid", "replaced manager", "missing daemon", "missing selector"} {
		t.Run(scenario, func(t *testing.T) {
			opts := testOpts(t, t.TempDir())
			want := "none"
			if scenario != "none" {
				if err := Bootstrap(opts, nil); err != nil {
					t.Fatal(err)
				}
				var err error
				want, err = os.Readlink(filepath.Join(opts.releaseDir(), "current"))
				if err != nil {
					t.Fatal(err)
				}
			}
			var path, target string
			switch scenario {
			case "replaced manager":
				path = filepath.Join(opts.binDir(), "execenvctl")
			case "missing daemon":
				path = opts.execenvPath()
			case "missing selector":
				path = filepath.Join(opts.releaseDir(), "current")
				target = "release-"
			}
			if path != "" {
				want = "invalid"
				if target == "" {
					target = filepath.Join(opts.releaseDir(), "current", filepath.Base(path))
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if scenario == "replaced manager" {
					mustWrite(t, path, linuxAMD64ELF("standalone"), 0755)
				}
				for action, err := range map[string]error{"bootstrap": Bootstrap(opts, nil), "upgrade": Upgrade(opts, nil)} {
					if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), target) {
						t.Errorf("%s: expected link %s to %s in error, got %v", action, path, target, err)
					}
				}
			}
			var out bytes.Buffer
			if err := Status(opts, &out); err != nil || !strings.Contains(out.String(), "generation="+want+"\n") {
				t.Fatalf("want generation %s, got %v %s", want, err, out.String())
			}
		})
	}
}
