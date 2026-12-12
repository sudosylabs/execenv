// Package files serves the plain file API over one workspace directory.
//
// Every path is opened beneath the workspace's root, so no path, link or
// rename can reach outside it. Writes and imports stage on the same disk
// and land by rename: a broken stream changes nothing.
package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/archive"
	"github.com/sudosylabs/execenv/internal/content"
	"github.com/sudosylabs/execenv/internal/tree"
)

// FS is one workspace.
type FS struct {
	home  string
	stage string
	// Own, when set, hands a created path to the workload's user.
	Own func(*os.Root, string) error
	// mu excludes readers while a multi-path change is being published.
	mu         sync.RWMutex
	transferMu sync.Mutex
	transfers  map[string]*transferLock
}

// New serves home, staging under stage, which must be on the same disk and
// outside home.
func New(home, stage string) (*FS, error) {
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return nil, err
	}
	return &FS{home: home, stage: stage}, nil
}

// Home is the workspace on the staging filesystem.
func (f *FS) Home() string { return f.home }

// Exclusive serializes publication with other changes and new reads. An
// export to a slow client must never keep the workload stopped.
func (f *FS) Exclusive(effect func() error) error {
	if !f.mu.TryLock() {
		return execenv.ErrBusy
	}
	defer f.mu.Unlock()
	return effect()
}

func direct(effect func() error) error { return effect() }

func (f *FS) workspace() (*os.Root, error) {
	root, err := os.OpenRoot(f.home)
	return root, notFound(err)
}

func directoryPath(name string) (string, error) {
	if name == "" {
		return ".", nil
	}
	return name, execenv.ValidatePath(name)
}

func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return execenv.ErrNotFound
	}
	return content.DiskError(err)
}

func info(root *os.Root, name, rel string, digest bool) (execenv.FileInfo, error) {
	st, err := root.Lstat(rel)
	if err != nil {
		return execenv.FileInfo{}, notFound(err)
	}
	if !st.IsDir() && !st.Mode().IsRegular() {
		return execenv.FileInfo{}, execenv.ErrInvalid
	}
	out := execenv.FileInfo{Path: name, Dir: st.IsDir(), Executable: st.Mode()&0o111 != 0 && !st.IsDir(), Modified: st.ModTime()}
	if !st.IsDir() {
		out.Size = st.Size()
		if digest {
			file, err := OpenRegular(root, rel, st)
			if err != nil {
				return execenv.FileInfo{}, notFound(err)
			}
			blob, err := content.Hash(file)
			_ = file.Close()
			if err != nil {
				return execenv.FileInfo{}, err
			}
			out.SHA256 = blob.Digest
		}
	}
	return out, nil
}

// Stat describes one path.
func (f *FS) Stat(name string, digest bool) (execenv.FileInfo, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rel, err := directoryPath(name)
	if err != nil {
		return execenv.FileInfo{}, err
	}
	root, err := f.workspace()
	if err != nil {
		return execenv.FileInfo{}, err
	}
	defer root.Close()
	return info(root, name, rel, digest)
}

// List walks dir to depth.
func (f *FS) List(dir string, depth int, digest bool) ([]execenv.FileInfo, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if depth < 1 {
		depth = 1
	}
	rel, err := directoryPath(dir)
	if err != nil {
		return nil, err
	}
	root, err := f.workspace()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []execenv.FileInfo
	var walk func(name, rel string, level int) error
	walk = func(name, rel string, level int) error {
		entries, err := fs.ReadDir(root.FS(), rel)
		if err != nil {
			return notFound(err)
		}
		for _, e := range entries {
			child := path.Join(name, e.Name())
			entry, err := info(root, child, path.Join(rel, e.Name()), digest)
			if errors.Is(err, execenv.ErrInvalid) {
				continue // links and devices are not workspace files
			}
			if err != nil {
				return err
			}
			if len(out) >= execenv.MaxListEntries {
				return execenv.ErrTooLarge
			}
			out = append(out, entry)
			if entry.Dir && level < depth {
				if err := walk(child, path.Join(rel, e.Name()), level+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(dir, rel, 1); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b execenv.FileInfo) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// ReadFile opens a regular file at offset.
func (f *FS) ReadFile(name string, offset int64) (io.ReadCloser, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if execenv.ValidatePath(name) != nil {
		return nil, execenv.ErrInvalid
	}
	root, err := f.workspace()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if err != nil {
		return nil, notFound(err)
	}
	if !st.Mode().IsRegular() || offset < 0 || offset > st.Size() {
		return nil, execenv.ErrInvalid
	}
	file, err := OpenRegular(root, name, st)
	if err != nil {
		return nil, notFound(err)
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// WriteFile stages body, checks the expected digest, then renames it into
// place.
func (f *FS) WriteFile(name string, body io.Reader, opts execenv.WriteOptions) (execenv.FileInfo, error) {
	return f.WriteFileAtCommit(name, body, opts, direct)
}

// WriteFileAtCommit streams and prepares the private file before asking
// commit to fence the writer and stop the workload for publication.
func (f *FS) WriteFileAtCommit(name string, body io.Reader, opts execenv.WriteOptions, commit func(func() error) error) (execenv.FileInfo, error) {
	if execenv.ValidatePath(name) != nil || body == nil || commit == nil {
		return execenv.FileInfo{}, execenv.ErrInvalid
	}
	var stage *os.File
	var err error
	if opts.TransferID == "" {
		if opts.Offset != 0 {
			return execenv.FileInfo{}, execenv.ErrInvalid
		}
		if stage, err = os.CreateTemp(f.stage, "write-*"); err != nil {
			return execenv.FileInfo{}, content.DiskError(err)
		}
	} else {
		if execenv.ValidateTransferID(opts.TransferID) != nil {
			return execenv.FileInfo{}, execenv.ErrInvalid
		}
		// Held for the whole write: a TransferOffset asked as a broken
		// stream is still landing waits for its last bytes.
		unlock := f.lockTransfer(opts.TransferID)
		defer unlock()
		f.expire()
		held, err := f.offset(opts.TransferID)
		if err != nil {
			return execenv.FileInfo{}, err
		}
		if opts.Offset != held {
			return execenv.FileInfo{}, execenv.ErrConflict
		}
		if stage, err = os.OpenFile(f.transfer(opts.TransferID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return execenv.FileInfo{}, content.DiskError(err)
		}
	}
	staged := stage.Name()
	_, err = io.Copy(stage, body)
	if cerr := stage.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// A broken transfer keeps what arrived for its retry.
		if opts.TransferID == "" {
			_ = os.Remove(staged)
		}
		return execenv.FileInfo{}, content.DiskError(err)
	}
	// A named upload refused before publication can retry at its full
	// offset. Successful publication moves the stage out of this directory.
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(staged)
		}
	}()
	sum := sha256.New()
	size, err := hashFile(staged, sum)
	if err != nil {
		return execenv.FileInfo{}, content.DiskError(err)
	}
	mode := os.FileMode(0o644)
	if opts.Executable {
		mode = 0o755
	}
	if err := os.Chmod(staged, mode); err != nil {
		return execenv.FileInfo{}, err
	}
	staging, err := os.OpenRoot(f.stage)
	if err != nil {
		return execenv.FileInfo{}, err
	}
	defer staging.Close()
	stagedName := filepath.Base(staged)
	if err := f.own(staging, stagedName); err != nil {
		return execenv.FileInfo{}, err
	}
	st, err := staging.Lstat(stagedName)
	if err != nil {
		return execenv.FileInfo{}, notFound(err)
	}
	err = commit(func() error {
		return f.Exclusive(func() error {
			root, err := f.workspace()
			if err != nil {
				return err
			}
			defer root.Close()
			parent, err := openDirectory(root, path.Dir(name))
			if err != nil {
				return err
			}
			defer parent.Close()
			base := path.Base(name)
			if err := expect(parent, base, opts.ExpectedSHA256); err != nil {
				return err
			}
			return publish(staging, stagedName, parent, base, opts.ExpectedSHA256 == execenv.ExpectAbsent)
		})
	})
	if err != nil {
		keep = opts.TransferID != "" && (errors.Is(err, execenv.ErrBusy) || errors.Is(err, execenv.ErrFrozen) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
		return execenv.FileInfo{}, err
	}
	return execenv.FileInfo{Path: name, Executable: opts.Executable, Size: size, SHA256: hex.EncodeToString(sum.Sum(nil)), Modified: st.ModTime()}, nil
}

// transfer is where a resumable write's bytes are kept.
func (f *FS) transfer(id string) string { return filepath.Join(f.stage, "transfer-"+id) }

// TransferOffset is how many bytes of transfer id are kept, once no write
// to it is under way.
func (f *FS) TransferOffset(id string) (int64, error) {
	if execenv.ValidateTransferID(id) != nil {
		return 0, execenv.ErrInvalid
	}
	unlock := f.lockTransfer(id)
	defer unlock()
	return f.offset(id)
}

type transferLock struct {
	mu    sync.Mutex
	users int
}

// lockTransfer keeps one lock only while a transfer has active or waiting
// users. Expiry skips busy transfers instead of waiting behind an upload.
func (f *FS) lockTransfer(id string) func() {
	return f.acquireTransfer(id, true)
}

func (f *FS) acquireTransfer(id string, wait bool) func() {
	f.transferMu.Lock()
	if f.transfers == nil {
		f.transfers = make(map[string]*transferLock)
	}
	lock := f.transfers[id]
	if lock == nil {
		lock = &transferLock{}
		f.transfers[id] = lock
	} else if !wait {
		f.transferMu.Unlock()
		return nil
	}
	lock.users++
	f.transferMu.Unlock()
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		f.transferMu.Lock()
		defer f.transferMu.Unlock()
		lock.users--
		if lock.users == 0 {
			delete(f.transfers, id)
		}
	}
}

func (f *FS) offset(id string) (int64, error) {
	st, err := os.Stat(f.transfer(id))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, content.DiskError(err)
	}
	if time.Since(st.ModTime()) > execenv.TransferExpiry {
		_ = os.Remove(f.transfer(id))
		return 0, nil
	}
	return st.Size(), nil
}

// expire drops transfers nothing has added to for TransferExpiry.
func (f *FS) expire() {
	entries, err := os.ReadDir(f.stage)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "transfer-") {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > execenv.TransferExpiry {
			id := strings.TrimPrefix(e.Name(), "transfer-")
			if unlock := f.acquireTransfer(id, false); unlock != nil {
				_, _ = f.offset(id) // recheck age under the lock
				unlock()
			}
		}
	}
}

// hashFile reads a staged body once to hash it and returns its size.
func hashFile(path string, sum io.Writer) (int64, error) {
	r, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	return io.Copy(sum, r)
}

func expect(root *os.Root, name, want string) error {
	if want == "" {
		return nil
	}
	st, err := root.Lstat(name)
	if want == execenv.ExpectAbsent {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return execenv.ErrConflict
	}
	if err != nil || !st.Mode().IsRegular() {
		return execenv.ErrConflict
	}
	file, err := OpenRegular(root, name, st)
	if err != nil {
		return execenv.ErrConflict
	}
	defer file.Close()
	blob, err := content.Hash(file)
	if err != nil || blob.Digest != want {
		return execenv.ErrConflict
	}
	return nil
}

func (f *FS) own(root *os.Root, name string) error {
	if f.Own == nil {
		return nil
	}
	return f.Own(root, name)
}

// MakeDirectory makes one directory, or every missing parent too.
func (f *FS) MakeDirectory(name string, parents bool) error {
	if !f.mu.TryLock() {
		return execenv.ErrBusy
	}
	defer f.mu.Unlock()
	if execenv.ValidatePath(name) != nil {
		return execenv.ErrInvalid
	}
	root, err := f.workspace()
	if err != nil {
		return err
	}
	defer root.Close()
	// Only undo paths created by this call, in child-first order. A
	// failed ownership handoff is a failed creation too.
	var created []string
	rollback := func(cause error) error {
		for _, sub := range slices.Backward(created) {
			if err := root.Remove(sub); err != nil {
				return ErrUncertain
			}
		}
		return cause
	}
	parts := strings.Split(name, "/")
	start := len(parts) - 1
	if parents {
		start = 0
	}
	for i := start; i < len(parts); i++ {
		sub := strings.Join(parts[:i+1], "/")
		if err := root.Mkdir(sub, 0o755); err != nil {
			if errors.Is(err, fs.ErrExist) {
				if st, serr := root.Lstat(sub); parents && serr == nil && st.IsDir() {
					continue
				}
				return rollback(execenv.ErrConflict)
			}
			return rollback(notFound(err))
		}
		created = append(created, sub)
		if err := f.own(root, sub); err != nil {
			return rollback(content.DiskError(err))
		}
	}
	return nil
}

// Move renames from to to.
func (f *FS) Move(from, to string) error {
	if !f.mu.TryLock() {
		return execenv.ErrBusy
	}
	defer f.mu.Unlock()
	if execenv.ValidatePath(from) != nil || execenv.ValidatePath(to) != nil || strings.HasPrefix(to+"/", from+"/") {
		return execenv.ErrInvalid
	}
	root, err := f.workspace()
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(from)
	if err != nil {
		return notFound(err)
	}
	if info.IsDir() {
		if err := fs.WalkDir(root.FS(), from, func(name string, _ fs.DirEntry, err error) error {
			if err != nil {
				return notFound(err)
			}
			_, err = tree.Rebase(name, from, to)
			return err
		}); err != nil {
			return err
		}
	}
	src, err := openDirectory(root, path.Dir(from))
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := openDirectory(root, path.Dir(to))
	if err != nil {
		return err
	}
	defer dst.Close()
	return publish(src, path.Base(from), dst, path.Base(to), true)
}

// Remove deletes a file, or a directory: an empty one, or any with
// recursive.
func (f *FS) Remove(name string, recursive bool) error {
	if !f.mu.TryLock() {
		return execenv.ErrBusy
	}
	defer f.mu.Unlock()
	if execenv.ValidatePath(name) != nil {
		return execenv.ErrInvalid
	}
	root, err := f.workspace()
	if err != nil {
		return err
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if err != nil {
		return notFound(err)
	}
	if st.IsDir() && recursive {
		return root.RemoveAll(name)
	}
	if err := root.Remove(name); err != nil {
		if st.IsDir() {
			return execenv.ErrConflict
		}
		return err
	}
	return nil
}

// Import unpacks archive under dir, all or nothing.
func (f *FS) Import(dir string, r io.Reader) error {
	return f.ImportAtCommit(dir, r, direct)
}

// ImportAtCommit stages all entries before asking commit to fence and
// stop the workload for the all-or-nothing publication.
func (f *FS) ImportAtCommit(dir string, r io.Reader, commit func(func() error) error) error {
	if r == nil || commit == nil {
		return execenv.ErrInvalid
	}
	rel, err := directoryPath(dir)
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(f.stage, "import-")
	if err != nil {
		return content.DiskError(err)
	}
	defer os.RemoveAll(stage)
	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer root.Close()
	var tops []string
	_, err = archive.Read(r, func(e archive.Entry, body io.Reader) error {
		if err := execenv.ValidatePath(path.Join(dir, e.Path)); err != nil {
			return err
		}
		if !strings.Contains(e.Path, "/") {
			tops = append(tops, e.Path)
		}
		if e.Dir {
			return content.DiskError(root.Mkdir(e.Path, 0o755))
		}
		mode := os.FileMode(0o644)
		if e.Executable {
			mode = 0o755
		}
		out, err := root.OpenFile(e.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return content.DiskError(err)
		}
		_, err = io.Copy(out, body)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		return content.DiskError(err)
	})
	if err != nil {
		if errors.Is(err, execenv.ErrQuota) {
			return err
		}
		return execenv.ErrInvalid
	}
	// The archive reader can stop at the tar end before the upload ends.
	// Finish receiving before publishing any staged entry.
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	if f.Own != nil {
		if err := fs.WalkDir(root.FS(), ".", func(p string, _ fs.DirEntry, err error) error {
			if err != nil || p == "." {
				return err
			}
			return f.Own(root, p)
		}); err != nil {
			return err
		}
	}
	return commit(func() error {
		return f.Exclusive(func() error {
			workspace, err := f.workspace()
			if err != nil {
				return err
			}
			defer workspace.Close()
			target, err := openDirectory(workspace, rel)
			if err != nil {
				return err
			}
			defer target.Close()
			for i, top := range tops {
				if err := publish(root, top, target, top, true); err != nil {
					var rollback error
					for _, back := range tops[:i] {
						rollback = errors.Join(rollback, publish(target, back, root, back, true))
					}
					if rollback != nil {
						return ErrUncertain
					}
					return err
				}
			}
			return nil
		})
	})
}

// ErrUncertain means a partial mutation could not be rolled back.
var ErrUncertain = errors.Join(execenv.ErrUnavailable, errors.New("file rollback failed"))

// Export writes an archive of paths to w.
func (f *FS) Export(paths []string, codec archive.Codec, w io.Writer) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	root, err := f.workspace()
	if err != nil {
		return err
	}
	defer root.Close()
	aw, err := archive.NewWriter(w, codec)
	if err != nil {
		return err
	}
	added := make(map[string]bool)
	var add func(name string) error
	add = func(name string) error {
		if added[name] {
			return nil
		}
		if parent := path.Dir(name); parent != "." && !added[parent] {
			if err := add(parent); err != nil {
				return err
			}
		}
		if err := execenv.ValidatePath(name); err != nil {
			return err
		}
		st, err := root.Lstat(name)
		if err != nil {
			return notFound(err)
		}
		added[name] = true
		switch {
		case st.IsDir():
			return aw.Dir(name)
		case st.Mode().IsRegular():
			file, err := OpenRegular(root, name, st)
			if err != nil {
				return notFound(err)
			}
			defer file.Close()
			return aw.File(name, st.Mode()&0o111 != 0, st.Size(), file)
		}
		return nil
	}
	for _, name := range paths {
		if err := execenv.ValidatePath(name); err != nil {
			return err
		}
		info, err := root.Lstat(name)
		if err != nil {
			return notFound(err)
		}
		if !info.IsDir() {
			if err := add(name); err != nil {
				return err
			}
			continue
		}
		err = fs.WalkDir(root.FS(), name, func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return notFound(err)
			}
			return add(p)
		})
		if err != nil {
			return err
		}
	}
	_, err = aw.Close()
	return err
}
