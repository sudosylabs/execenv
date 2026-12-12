// Package content keeps file bodies on disk, addressed by SHA-256.
//
// A body arrives as a stream and is hashed while it is written, so no body
// is ever held in memory and none is limited by it. Each body is stored
// once, under its digest; what nothing references any more is swept. A
// full disk is execenv.ErrQuota.
package content

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sudosylabs/execenv"
)

// Blob names one body: its digest and size. Two blobs with the same digest
// are the same bytes.
type Blob struct {
	Digest string
	Size   int64
}

// Store is a directory of bodies. It is safe for concurrent use: writers
// stage under unique names and publish by rename.
type Store struct {
	dir string
	// mu serializes publication, pin transitions and collection. Streaming
	// stays outside this lock. The stage name itself is pinned until close.
	mu   sync.Mutex
	pins map[string]int
}

// stagePrefix marks bodies still being written; a sweep removes stale ones.
const stagePrefix = ".stage-"

// Open returns the store in dir, creating it.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir, pins: make(map[string]int)}, nil
}

// Dir is where the store keeps its bodies.
func (s *Store) Dir() string { return s.dir }

func (s *Store) path(b Blob) string { return filepath.Join(s.dir, b.Digest) }

// Put stores r's bytes.
func (s *Store) Put(r io.Reader) (Blob, error) {
	return s.put(r, false)
}

// PutPinned keeps a completed body live through registration. Release
// exactly once after registration, even when the fence rejects it.
func (s *Store) PutPinned(r io.Reader) (Blob, error) {
	return s.put(r, true)
}

func (s *Store) put(r io.Reader, pinned bool) (Blob, error) {
	s.mu.Lock()
	stage, err := os.CreateTemp(s.dir, stagePrefix+"*")
	if err != nil {
		s.mu.Unlock()
		return Blob{}, diskError(err)
	}
	name := stage.Name()
	key := filepath.Base(name)
	s.pins[key]++
	s.mu.Unlock()
	sum := sha256.New()
	size, err := io.Copy(io.MultiWriter(stage, sum), r)
	if cerr := stage.Close(); err == nil {
		err = cerr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pins, key)
	if err != nil {
		_ = os.Remove(name)
		return Blob{}, diskError(err)
	}
	b := Blob{Digest: hex.EncodeToString(sum.Sum(nil)), Size: size}
	if err := os.Rename(name, s.path(b)); err != nil {
		_ = os.Remove(name)
		return Blob{}, diskError(err)
	}
	if pinned {
		s.pins[b.Digest]++
	}
	return b, nil
}

func (s *Store) Release(b Blob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pins[b.Digest] <= 1 {
		delete(s.pins, b.Digest)
	} else {
		s.pins[b.Digest]--
	}
}

// Has reports whether b is stored.
func (s *Store) Has(b Blob) bool {
	info, err := os.Stat(s.path(b))
	return err == nil && info.Size() == b.Size
}

// Open opens b for reading.
func (s *Store) Open(b Blob) (*os.File, error) {
	f, err := os.Open(s.path(b))
	if err != nil {
		return nil, execenv.ErrConflict
	}
	return f, nil
}

// Place writes b at dest with mode, replacing what is there. It copies, so
// later writes to dest never change the stored body.
func (s *Store) Place(b Blob, dest string, mode os.FileMode) error {
	src, err := s.Open(b)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := filepath.Join(filepath.Dir(dest), ".execenv-"+rand.Text())
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return diskError(err)
	}
	_, err = io.Copy(out, src)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dest)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return diskError(err)
	}
	return nil
}

// sweepGrace protects a body just written and not yet referenced, and a
// stage still being written, from a concurrent sweep.
const sweepGrace = 2 * time.Minute

// Sweep removes every body live does not name, and every abandoned stage,
// once they are older than the grace.
func (s *Store) Sweep(live map[string]bool) error {
	return s.sweep(live, time.Now().Add(-sweepGrace))
}

// SweepUnpinned immediately reclaims unreferenced bodies. The journal
// explicitly pins every active stream and pending registration.
func (s *Store) SweepUnpinned(live map[string]bool) error {
	return s.sweep(live, time.Time{})
}

func (s *Store) sweep(live map[string]bool, cutoff time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || s.pins[name] != 0 || live[name] || (len(name) != 2*sha256.Size && !strings.HasPrefix(name, stagePrefix)) {
			continue
		}
		if !cutoff.IsZero() {
			if info, err := entry.Info(); err != nil || !info.ModTime().Before(cutoff) {
				continue
			}
		}
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Remove deletes b now. Callers use it only for a body they know nothing
// else references.
func (s *Store) Remove(b Blob) { _ = os.Remove(s.path(b)) }

// Hash returns r's digest and size without storing it.
func Hash(r io.Reader) (Blob, error) {
	sum := sha256.New()
	size, err := io.Copy(sum, r)
	if err != nil {
		return Blob{}, err
	}
	return Blob{Digest: hex.EncodeToString(sum.Sum(nil)), Size: size}, nil
}

// diskError maps a full disk or quota to ErrQuota.
func diskError(err error) error {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return execenv.ErrQuota
	}
	return err
}

// DiskError is diskError for callers writing the workspace themselves.
func DiskError(err error) error { return diskError(err) }
