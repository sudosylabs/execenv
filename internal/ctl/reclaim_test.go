package ctl

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sudosylabs/execenv/daemon"
)

func TestReclaimHonorsSavedMachinesTemplatesAndExternalFiles(t *testing.T) {
	t.Parallel()
	opts := releaseFixture(t, bootstrappedWithFixture(t, t.TempDir()))
	doc, err := loadHost(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	old := doc.Images[0]
	saved := filepath.Join(doc.WorkDir, "grants", "saved")
	template := filepath.Join(doc.WorkDir, "templates", "old")
	external := filepath.Join(opts.State, "images", "private")
	for _, dir := range []string{saved, template, external} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	state, err := json.Marshal(map[string]any{"suspended": true, "boot_image": old})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(saved, "state.json"), state, 0o600)
	mustWrite(t, filepath.Join(template, "template.json"), []byte(fmt.Sprintf(`{"hash":%q}`, old.Hash)), 0o600)
	externalDisk := filepath.Join(external, "rootfs")
	mustWrite(t, externalDisk, []byte("external file"), 0o600)
	if err := Install(opts, "fixture", nil); err != nil {
		t.Fatal(err)
	}
	if !fileExists(old.Rootfs) {
		t.Fatal("replacement deleted a saved machine dependency")
	}
	if err := os.RemoveAll(saved); err != nil {
		t.Fatal(err)
	}
	if err := Collect(opts, nil); err != nil {
		t.Fatal(err)
	}
	if !fileExists(old.Rootfs) {
		t.Fatal("collection deleted a template dependency")
	}
	if err := os.RemoveAll(template); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(saved, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Collect(opts, nil); err != nil {
		t.Fatal(err)
	}
	if !fileExists(old.Rootfs) {
		t.Fatal("unknown recovery inventory failed open")
	}
	if err := os.RemoveAll(saved); err != nil {
		t.Fatal(err)
	}
	if err := Collect(opts, nil); err != nil {
		t.Fatal(err)
	}
	if fileExists(old.Rootfs) || fileExists(old.Kernel) {
		t.Fatal("unreferenced generation survived collection")
	}
	if !fileExists(externalDisk) {
		t.Fatal("collection changed unmanaged files")
	}
}

func TestCatalogBudgetCoversTheStagedAndSelectedGenerations(t *testing.T) {
	t.Parallel()
	opts := releaseFixture(t, bootstrappedWithFixture(t, t.TempDir()))
	doc, err := loadHost(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	old := doc.Images[0]
	doc.CatalogBytes = int64(len("kernel-bytesrootfs-bytesnext kernelnext disk")) - 1
	if err := daemon.Save(opts.configPath(), doc); err != nil {
		t.Fatal(err)
	}
	if err := Install(opts, "fixture", nil); !errors.Is(err, errCatalogFull) {
		t.Fatalf("oversized generation: %v", err)
	}
	if !fileExists(old.Rootfs) {
		t.Fatal("budget rejection lost current image")
	}
	doc.CatalogBytes++
	if err := daemon.Save(opts.configPath(), doc); err != nil {
		t.Fatal(err)
	}
	if err := Install(opts, "fixture", nil); err != nil {
		t.Fatal(err)
	}
	if fileExists(old.Rootfs) {
		t.Fatal("replacement leaked prior generation")
	}
}

func TestCollectInterruptedMultiImageStaging(t *testing.T) {
	t.Parallel()
	opts := bootstrappedWithFixture(t, t.TempDir())
	doc, err := loadHost(opts.configPath())
	if err != nil {
		t.Fatal(err)
	}
	alias := doc.Images[0]
	alias.ID = "other"
	doc.Images = append(doc.Images, alias)
	if err := daemon.Save(opts.configPath(), doc); err != nil {
		t.Fatal(err)
	}
	digest := hashBytes([]byte("next kernelnext disk"))
	index := fmt.Sprintf(`{"kernel":"kernel","images":[
        {"id":"fixture","rootfs":"disk","hash":%q},
        {"id":"other","rootfs":"missing","hash":%q}
    ]}`, digest, hashBytes(nil))
	files := map[string][]byte{"index.json": []byte(index), "execenv": linuxAMD64ELF("daemon"), "execenvctl": linuxAMD64ELF("manager"),
		"kernel": []byte("next kernel"), "disk": []byte("next disk")}
	files[checksumName] = checksumFile(files)
	opts.ReleaseURL = newReleaseServer(t, files).URL
	if err := Upgrade(opts, nil); err == nil {
		t.Fatal("missing second image succeeded")
	}
	staged := filepath.Join(opts.State, "images", digest, "rootfs")
	if !fileExists(staged) {
		t.Fatal("first image was not staged")
	}
	if err := Collect(opts, nil); err != nil {
		t.Fatal(err)
	}
	if fileExists(staged) || !fileExists(alias.Rootfs) {
		t.Fatal("wrong artifacts reclaimed")
	}
}
