package remote_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/testhost"
	"github.com/sudosylabs/execenv/memory"
)

func TestRemoteSemanticReplayAndImmutableStreamingContent(t *testing.T) {
	inner, err := testhost.New(t, memory.Config{Images: []execenv.Image{"default"}})
	if err != nil {
		t.Fatal(err)
	}
	first, second := serveInner(t, inner), serveInner(t, inner)
	spec := execenv.Spec{ID: "semantic", Image: "default"}
	env, err := first.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Revoke(t.Context())
	other, err := second.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	one, two := env, other
	fence := execenv.ProjectionFence{ExecutionGrantID: env.ID(), EnvironmentEpoch: one.Epoch(), FenceRevision: 1}
	if _, err := one.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := one.InitializeProjection(t.Context(), execenv.ProjectionInitialization{Fence: fence, MutationID: "init"}); err != nil {
		t.Fatal(err)
	}
	captured := bytes.Repeat([]byte("capture-time content\n"), 20000)
	if err := inner.WriteGuest(t.Context(), env.ID(), "file", captured); err != nil {
		t.Fatal(err)
	}
	page, err := one.Observe(t.Context(), execenv.ObserveRequest{Fence: fence, After: 0, Limit: 128})
	if err != nil || len(page.Observations) != 1 {
		t.Fatalf("observe: %+v %v", page, err)
	}
	reader, err := two.OpenObservationContent(t.Context(), fence, *page.Observations[0].Content)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	closeErr := reader.Close()
	if err != nil || closeErr != nil || !bytes.Equal(body, captured) {
		t.Fatalf("streamed body differs: %v %v", err, closeErr)
	}
	if err := inner.WriteGuest(t.Context(), env.ID(), "file", []byte("later content")); err != nil {
		t.Fatal(err)
	}
	replay, err := two.Observe(t.Context(), execenv.ObserveRequest{Fence: fence, After: 0, Limit: 1})
	if err != nil || len(replay.Observations) != 1 || *replay.Observations[0].Content != *page.Observations[0].Content {
		t.Fatalf("reconnect replay: %+v %v", replay, err)
	}
	if _, err := two.OpenObservationContent(t.Context(), fence, *page.Observations[0].Content); !errors.Is(err, execenv.ErrStale) {
		t.Fatalf("changed body = %v, want ErrStale", err)
	}
	upload, err := two.UploadProjectionContent(t.Context(), fence, bytes.NewReader(captured))
	if err != nil {
		t.Fatal(err)
	}
	accepted := execenv.ProjectionMutation{JournalCursor: 1, EntryID: "accepted-guest", Kind: execenv.ProjectionFile, Operation: execenv.ProjectionCreate, Path: "file", ResultingContentVersion: "v1", Content: &upload}
	binding := execenv.ObservationProjection{Fence: fence, HostSequence: 1, Mutation: accepted}
	if err := two.ConfirmObservationProjection(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	if err := two.AcknowledgeObservations(t.Context(), fence, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := one.ApplyProjection(t.Context(), execenv.ProjectionApply{Fence: fence, MutationID: "accepted-outcome", ThroughWorkspaceCursor: 1, ExpectedHostCursor: 2, Mutations: []execenv.ProjectionMutation{accepted}}); err != nil {
		t.Fatal(err)
	}
	if err := one.ConfirmObservationProjection(t.Context(), binding); err != nil {
		t.Fatalf("confirmation retry after acknowledgement: %v", err)
	}
	latest, err := inner.ReadGuest(t.Context(), env.ID(), "file")
	if err != nil || string(latest) != "later content" {
		t.Fatal("confirmed echo overwrote later guest content")
	}
	if _, err := one.OpenObservationContent(t.Context(), fence, *page.Observations[0].Content); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("acknowledged content accessible: %v", err)
	}
	if _, err := one.Observe(t.Context(), execenv.ObserveRequest{Fence: fence, After: 0, Limit: 128}); !errors.Is(err, execenv.ErrLagged) {
		t.Fatalf("retired prefix silently skipped: %v", err)
	}
	page, err = one.Observe(t.Context(), execenv.ObserveRequest{Fence: fence, After: 1, Limit: 128})
	if err != nil || len(page.Observations) != 1 || page.Observations[0].HostSequence != 2 {
		t.Fatalf("remaining event: %+v %v", page, err)
	}
	frozen := fence
	frozen.FenceRevision++
	if _, err := two.Control(t.Context(), execenv.ControlRequest{Fence: frozen, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	if _, err := one.OpenObservationContent(t.Context(), fence, *page.Observations[0].Content); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("stale fence read: %v", err)
	}
}

func TestRemoteInitialProjectionRetainsLargeSnapshot(t *testing.T) {
	inner, err := testhost.New(t, memory.Config{Images: []execenv.Image{"default"}})
	if err != nil {
		t.Fatal(err)
	}
	client := serveInner(t, inner)
	env, err := client.Ensure(t.Context(), execenv.Spec{ID: "large-initial", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer env.Revoke(t.Context())
	projection := env
	fence := execenv.ProjectionFence{ExecutionGrantID: env.ID(), EnvironmentEpoch: projection.Epoch(), FenceRevision: 1}
	if _, err := projection.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
		t.Fatal(err)
	}
	request := execenv.ProjectionInitialization{Fence: fence, MutationID: "initial"}
	path := ""
	for i := 0; i < 3; i++ {
		if path != "" {
			path += "/"
		}
		path += strings.Repeat("&", execenv.MaxSegmentBytes)
		request.Entries = append(request.Entries, execenv.ProjectionEntry{EntryID: fmt.Sprintf("parent-%d", i), Kind: execenv.ProjectionDirectory, Path: path})
	}
	for i := len(request.Entries); i < 1200; i++ {
		request.Entries = append(request.Entries, execenv.ProjectionEntry{EntryID: fmt.Sprintf("entry-%d", i), Kind: execenv.ProjectionDirectory, Path: fmt.Sprintf("%s/%04d", path, i)})
	}
	raw, _ := json.Marshal(request)
	if len(raw) <= execenv.MaxProjectionMetadataBytes {
		t.Fatal("fixture did not exceed incremental limit")
	}
	receipt, err := projection.InitializeProjection(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := projection.InitializeProjection(t.Context(), request)
	if err != nil || !reflect.DeepEqual(replay, receipt) {
		t.Fatalf("large initial replay: %v", err)
	}
	if receipt.AppliedWorkspaceCursor != 0 {
		t.Fatal("initialization invented a Workspace cursor")
	}
}
