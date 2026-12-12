package files

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/archive"
)

func TestWorkspaceFileOperations(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "workspace")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	files, err := New(home, filepath.Join(dir, "stage"))
	if err != nil {
		t.Fatal(err)
	}
	if err := files.MakeDirectory("parent/child", true); err != nil {
		t.Fatal(err)
	}
	written, err := files.WriteFile("parent/child/file", strings.NewReader("hello"), execenv.WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := files.List("parent", 2, true)
	if err != nil || len(listed) != 2 || listed[1] != written {
		t.Fatalf("listed = %+v, %v; file = %+v", listed, err, written)
	}
	r, err := files.ReadFile(written.Path, 1)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil || string(got) != "ello" {
		t.Fatalf("read = %q, %v", got, err)
	}
	var buf bytes.Buffer
	if err := files.Export([]string{"parent"}, archive.CodecNone, &buf); err != nil {
		t.Fatal(err)
	}
	if err := files.Move("parent", "before"); err != nil {
		t.Fatal(err)
	}
	if err := files.Import("", &buf); err != nil {
		t.Fatal(err)
	}
	imported, err := files.Stat(written.Path, true)
	if err != nil || imported.SHA256 != written.SHA256 {
		t.Fatalf("imported = %+v, %v", imported, err)
	}
	if err := files.Remove("before", true); err != nil {
		t.Fatal(err)
	}
	if _, err := files.Stat("before", false); !errors.Is(err, execenv.ErrNotFound) {
		t.Fatalf("removed directory: %v", err)
	}
}

func TestOpenRegularChecksFileIdentity(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"first", "second"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	listed, err := root.Lstat("first")
	if err != nil {
		t.Fatal(err)
	}
	file, err := OpenRegular(root, "second", listed)
	if file != nil {
		_ = file.Close()
	}
	if !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("changed file identity: %v", err)
	}
}

func newWorkspace(t *testing.T) *FS {
	t.Helper()
	f, err := New(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestWriteChecksLatestDestination(t *testing.T) {
	f := newWorkspace(t)
	for _, absent := range []bool{false, true} {
		name := fmt.Sprintf("file-%t", absent)
		want := execenv.ExpectAbsent
		if !absent {
			original, err := f.WriteFile(name, strings.NewReader("old"), execenv.WriteOptions{})
			if err != nil {
				t.Fatal(err)
			}
			want = original.SHA256
		}
		full := filepath.Join(f.home, name)
		f.Own = func(*os.Root, string) error { return os.WriteFile(full, []byte("late"), 0600) }
		_, err := f.WriteFile(name, strings.NewReader("new"), execenv.WriteOptions{ExpectedSHA256: want})
		if !errors.Is(err, execenv.ErrConflict) {
			t.Fatalf("absent %t: %v", absent, err)
		}
		data, err := os.ReadFile(full)
		if err != nil || string(data) != "late" {
			t.Fatalf("late data lost: %v", err)
		}
	}
}

func makeArchive(t *testing.T, names ...string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	w, err := archive.NewWriter(&buf, archive.CodecNone)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := w.Dir(name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestImportCannotReplaceNewDestination(t *testing.T) {
	f := newWorkspace(t)
	f.Own = func(*os.Root, string) error {
		return os.MkdirAll(filepath.Join(f.home, "b"), 0700)
	}
	if err := f.Import("", makeArchive(t, "a", "b")); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("late import collision: %v", err)
	}
	if _, err := f.Stat("a", false); !errors.Is(err, execenv.ErrNotFound) {
		t.Fatalf("partial import remained: %v", err)
	}
	if _, err := f.Stat("b", false); err != nil {
		t.Fatalf("original destination lost: %v", err)
	}
}

func TestValidateRebasedPaths(t *testing.T) {
	f := newWorkspace(t)
	dir := strings.Repeat("x/", execenv.MaxPathSegments-2) + "x"
	if err := f.MakeDirectory(dir, true); err != nil {
		t.Fatal(err)
	}
	if err := f.MakeDirectory("a/b", true); err != nil {
		t.Fatal(err)
	}
	if err := f.Move("a", dir+"/a"); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("overdeep move: %v", err)
	}
	if err := f.Import(dir, makeArchive(t, "a", "a/b")); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("overdeep import: %v", err)
	}
	if _, err := f.Stat(dir+"/a", false); !errors.Is(err, execenv.ErrNotFound) {
		t.Fatalf("partial destination: %v", err)
	}
	if _, err := f.Stat("a/b", false); err != nil {
		t.Fatalf("source damaged: %v", err)
	}
}

func TestTransferLocksBoundedAndExpirySkipsActive(t *testing.T) {
	f := newWorkspace(t)
	for i := range 1000 {
		if _, err := f.TransferOffset(fmt.Sprintf("transfer-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.transfers); n != 0 {
		t.Fatalf("%d historic locks retained", n)
	}
	name := f.transfer("active")
	if err := os.WriteFile(name, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * execenv.TransferExpiry)
	if err := os.Chtimes(name, old, old); err != nil {
		t.Fatal(err)
	}
	unlock := f.lockTransfer("active")
	f.expire()
	unlock()
	if _, err := os.Stat(name); err != nil {
		t.Fatalf("active transfer removed: %v", err)
	}
	f.expire()
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired transfer kept: %v", err)
	}
}

func TestFullPathBytesAfterMoveAndImport(t *testing.T) {
	f := newWorkspace(t)
	if err := f.MakeDirectory("a/b/c", true); err != nil {
		t.Fatal(err)
	}
	part := strings.Repeat("x", execenv.MaxSegmentBytes)
	dir := strings.TrimSuffix(strings.Repeat(part+"/", 16), "/")
	if err := execenv.ValidatePath(dir); err != nil || len(dir) != execenv.MaxPathBytes-1 {
		t.Fatal("fixture destination should be representable by itself")
	}
	if err := f.Move("a", dir); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("too-long descendant in move: %v", err)
	}
	if err := f.Import(dir, makeArchive(t, "a")); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("too-long import: %v", err)
	}
	if _, err := f.Stat("a/b/c", false); err != nil {
		t.Fatalf("source damaged: %v", err)
	}
}

func TestDirectoryFailureRollsBackNewParentsOnly(t *testing.T) {
	f := newWorkspace(t)
	if err := f.MakeDirectory("keep", false); err != nil {
		t.Fatal(err)
	}
	f.Own = func(_ *os.Root, name string) error {
		if strings.HasSuffix(name, "fail") {
			return execenv.ErrQuota
		}
		return nil
	}
	for _, parents := range []bool{false, true} {
		dir := "keep/fail"
		if parents {
			dir = "keep/new/child/fail"
		}
		if err := f.MakeDirectory(dir, parents); !errors.Is(err, execenv.ErrQuota) {
			t.Fatalf("failed creation: %v", err)
		}
		if entries, err := f.List("keep", 4, false); err != nil || len(entries) != 0 {
			t.Fatalf("rollback left %d entries, %v", len(entries), err)
		}
	}
}

func TestDirectoryRollbackFailureIsUncertain(t *testing.T) {
	f := newWorkspace(t)
	f.Own = func(root *os.Root, name string) error {
		if err := root.Mkdir(name+"/child", 0700); err != nil {
			return err
		}
		return execenv.ErrQuota
	}
	if err := f.MakeDirectory("dir", false); !errors.Is(err, ErrUncertain) || errors.Is(err, execenv.ErrQuota) {
		t.Fatalf("uncertain failure: %v", err)
	}
}

func TestMoveRenamesSymlinkItself(t *testing.T) {
	for _, kind := range []string{"absolute", "dangling", "directory"} {
		t.Run(kind, func(t *testing.T) {
			f := newWorkspace(t)
			dir := filepath.Join(f.home, "folder")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			target := map[string]string{"absolute": dir, "dangling": "missing", "directory": "folder"}[kind]
			if err := os.Symlink(target, filepath.Join(f.home, "link")); err != nil {
				t.Fatal(err)
			}
			if err := f.Move("link", "renamed"); err != nil {
				t.Fatal(err)
			}
			if got, err := os.Readlink(filepath.Join(f.home, "renamed")); err != nil || got != target {
				t.Fatalf("renamed: %q, %v", got, err)
			}
			if _, err := os.Lstat(filepath.Join(f.home, "link")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("source: %v", err)
			}
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				t.Fatal("target changed")
			}
		})
	}
}

func TestBusyUploadRetriesWithoutResending(t *testing.T) {
	f := newWorkspace(t)
	if _, err := f.WriteFile("existing", strings.NewReader("read"), execenv.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer r.Close()
	go func() { _ = w.CloseWithError(f.Export([]string{"existing"}, archive.CodecNone, w)) }()
	// Leave the exporter blocked in its first write with the read lock held.
	if _, err := io.ReadFull(r, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	opts := execenv.WriteOptions{TransferID: "busy", ExpectedSHA256: execenv.ExpectAbsent}
	const body = "complete upload"
	_, err := f.WriteFile("new", strings.NewReader(body), opts)
	if !errors.Is(err, execenv.ErrBusy) {
		t.Fatalf("commit: %v", err)
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatal(err)
	}
	opts.Offset, err = f.TransferOffset(opts.TransferID)
	if err != nil || opts.Offset != int64(len(body)) {
		t.Fatalf("staged offset %d: %v", opts.Offset, err)
	}
	if _, err := f.WriteFile("new", strings.NewReader(""), opts); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(f.home, "new")); err != nil || string(got) != body {
		t.Fatalf("retry: %q, %v", got, err)
	}
	if n, err := f.TransferOffset(opts.TransferID); err != nil || n != 0 {
		t.Fatalf("after publish: %d %v", n, err)
	}
	opts.Offset = 0
	if _, err := f.WriteFile("new", strings.NewReader(body), opts); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("expected conflict: %v", err)
	}
	if n, err := f.TransferOffset(opts.TransferID); err != nil || n != 0 {
		t.Fatalf("after conflict: %d %v", n, err)
	}
}
