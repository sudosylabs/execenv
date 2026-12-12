//go:build darwin || linux

package ctl

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCatalogUnderPrivateUmask(t *testing.T) {
	// Umask is process-wide. Use a child so other tests cannot observe it.
	if os.Getenv("EXECENV_TEST_PRIVATE_UMASK") == "" {
		child := exec.Command(os.Args[0], "-test.run=^TestCatalogUnderPrivateUmask$")
		child.Env = append(os.Environ(), "EXECENV_TEST_PRIVATE_UMASK=1")
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	old := unix.Umask(0o077)
	defer unix.Umask(old)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.URL.Path[1:]))
	}))
	defer srv.Close()
	opt := Options{State: t.TempDir()}
	for _, entry := range []IndexImage{
		{ID: "single", Rootfs: "rootfs", Hash: hashBytes([]byte("kernelrootfs"))},
		{ID: "multipart", Parts: []IndexPart{
			{Name: "root", Size: 4, SHA256: hashBytes([]byte("root"))},
			{Name: "image", Size: 5, SHA256: hashBytes([]byte("image"))},
		}, Hash: hashBytes([]byte("kernelrootimage"))},
	} {
		img, err := prepareCatalogImage(opt, srv.URL, "kernel", entry, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{img.Kernel, img.Rootfs} {
			info, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o644 {
				t.Errorf("%s image file mode = %o", entry.ID, info.Mode().Perm())
			}
		}
		if err := os.Chmod(img.Rootfs, 0o600); err != nil {
			t.Fatal(err)
		}
		repaired, err := prepareCatalogImage(opt, srv.URL, "kernel", entry, nil)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(repaired.Rootfs); err != nil || info.Mode().Perm() != 0o644 {
			t.Errorf("%s image was not repaired", entry.ID)
		}
	}
}
