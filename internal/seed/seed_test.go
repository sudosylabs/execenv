package seed

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/archive"
)

func TestSeedStagingBudgetAcrossConcurrentUploads(t *testing.T) {
	store, err := Open(t.TempDir(), Budget{Bytes: 4, Entries: 1})
	if err != nil {
		t.Fatal(err)
	}
	first, firstBody := encodedSeed(t, "a", "1234")
	second, secondBody := encodedSeed(t, "b", "ABCD")
	entered := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.Prepare = func(ctx context.Context, _ string, _ func(int64) error) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() { _, err := store.Put(ctx, first, bytes.NewReader(firstBody)); done <- err }()
	<-entered
	if _, err := store.Put(t.Context(), second, bytes.NewReader(secondBody)); !errors.Is(err, execenv.ErrQuota) {
		t.Fatalf("concurrent quota = %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("first upload = %v", err)
	}
	store.Prepare = nil
	if seed, err := store.Put(t.Context(), second, bytes.NewReader(secondBody)); err != nil || seed.Entries != 1 || seed.Bytes != 4 {
		t.Fatalf("exact-limit upload after cancellation: %+v, %v", seed, err)
	}
	if held, err := store.Put(t.Context(), second, unreadable{}); err != nil || held.Digest != second {
		t.Fatalf("deduplicated seed read the upload: %+v, %v", held, err)
	}
}

func TestSeedStagingBudgetReleasesOnFailure(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, Budget{Bytes: 4, Entries: 1})
	if err != nil {
		t.Fatal(err)
	}
	good, body := encodedSeed(t, "a", "1234")
	over, overBody := encodedSeed(t, "a", "12345")
	if _, err := store.Put(t.Context(), over, bytes.NewReader(overBody)); !errors.Is(err, execenv.ErrQuota) {
		t.Fatalf("byte budget = %v", err)
	}
	if _, err := store.Put(t.Context(), over, bytes.NewReader(body)); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("bad digest = %v", err)
	}
	store.Prepare = func(_ context.Context, _ string, reserve func(int64) error) error { return reserve(1) }
	if _, err := store.Put(t.Context(), good, bytes.NewReader(body)); !errors.Is(err, execenv.ErrQuota) {
		t.Fatalf("preparation budget = %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("unpublished stages remain: %v, %v", entries, err)
	}
	store.Prepare = nil
	if _, err := store.Put(t.Context(), good, bytes.NewReader(body)); err != nil {
		t.Fatalf("budget remained reserved after failed uploads: %v", err)
	}

	var buf bytes.Buffer
	w, err := archive.NewWriter(&buf, archive.CodecGzip)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := w.Dir(name); err != nil {
			t.Fatal(err)
		}
	}
	digest, err := w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(t.Context(), digest, &buf); !errors.Is(err, execenv.ErrQuota) {
		t.Fatalf("metadata budget = %v", err)
	}
	if _, err := store.Get(good); err != nil {
		t.Fatalf("a staging refusal changed an existing seed: %v", err)
	}
}

type unreadable struct{}

func (unreadable) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func encodedSeed(t *testing.T, name, data string) (string, []byte) {
	t.Helper()
	var raw bytes.Buffer
	w, err := archive.NewWriter(&raw, archive.CodecGzip)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.File(name, false, int64(len(data)), strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	digest, err := w.Close()
	if err != nil {
		t.Fatal(err)
	}
	return digest, raw.Bytes()
}
