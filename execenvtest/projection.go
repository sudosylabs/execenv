package execenvtest

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
)

func runProjection(t *testing.T, factory Factory) {
	t.Run("journal projection preserves terminal and exact retry", func(t *testing.T) {
		host := factory(t, Config{})
		env, err := host.Ensure(t.Context(), execenv.Spec{ID: "journal", Image: "default"})
		if err != nil {
			t.Fatal(err)
		}
		projected := env
		fence := execenv.ProjectionFence{ExecutionGrantID: env.ID(), EnvironmentEpoch: projected.Epoch(), FenceRevision: 1}
		if _, err := projected.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
			t.Fatal(err)
		}
		body := bytes.Repeat([]byte("initial\n"), 20000)
		content, err := projected.UploadProjectionContent(t.Context(), fence, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		initial := execenv.ProjectionInitialization{Fence: fence, MutationID: "init", WorkspaceCursor: 10, Entries: []execenv.ProjectionEntry{{EntryID: "dir-id", Path: "dir", Kind: execenv.ProjectionDirectory}, {EntryID: "file-id", Path: "dir/file", Kind: execenv.ProjectionFile, ContentVersion: "v1", Content: &content}}}
		receipt, err := projected.InitializeProjection(t.Context(), initial)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := projected.InitializeProjection(t.Context(), initial)
		if err != nil || !reflect.DeepEqual(receipt, replay) {
			t.Fatalf("initialization retry: %+v %v", replay, err)
		}
		sh := StartShell(t, env, fence, "sh")
		saved := bytes.Repeat([]byte("saved\n"), 20000)
		content, err = projected.UploadProjectionContent(t.Context(), fence, bytes.NewReader(saved))
		if err != nil {
			t.Fatal(err)
		}
		apply := execenv.ProjectionApply{Fence: fence, MutationID: "save", FromWorkspaceCursor: 10, ThroughWorkspaceCursor: 12, Mutations: []execenv.ProjectionMutation{
			{JournalCursor: 11, EntryID: "dir-id", Operation: execenv.ProjectionMove, Kind: execenv.ProjectionDirectory, Path: "dir", DestinationPath: "moved"},
			{JournalCursor: 12, EntryID: "file-id", Operation: execenv.ProjectionWrite, Kind: execenv.ProjectionFile, Path: "moved/file", ExpectedContentVersion: "v1", ResultingContentVersion: "v2", Content: &content},
		}}
		receipt, err = projected.ApplyProjection(t.Context(), apply)
		if err != nil || receipt.AppliedWorkspaceCursor != 12 {
			t.Fatalf("apply: %+v %v", receipt, err)
		}
		replay, err = projected.ApplyProjection(t.Context(), apply)
		if err != nil || !reflect.DeepEqual(receipt, replay) {
			t.Fatalf("apply retry: %+v %v", replay, err)
		}
		if err := sh.Type("echo same shell"); err != nil {
			t.Fatalf("shell lost on save: %v", err)
		}
		if info, err := env.Process(t.Context(), "sh"); err != nil || !info.Running {
			t.Fatalf("save ended the shell: %+v %v", info, err)
		}
		apply.Mutations[1].ResultingContentVersion = "v3"
		if _, err := projected.ApplyProjection(t.Context(), apply); !errors.Is(err, execenv.ErrConflict) {
			t.Fatal("mutation ID rebound")
		}
		freeze := fence
		freeze.FenceRevision++
		if _, err := projected.Control(t.Context(), execenv.ControlRequest{Fence: freeze, State: execenv.ControlFrozen}); err != nil {
			t.Fatal(err)
		}
		if _, err := projected.ApplyProjection(t.Context(), apply); !errors.Is(err, execenv.ErrConflict) {
			t.Fatalf("old revision accepted: %v", err)
		}
		if err := env.Revoke(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("journal handles byte limit names across mutations", func(t *testing.T) {
		host := factory(t, Config{})
		env, fence := occupyRunning(t, host, "long-names")
		defer env.Revoke(t.Context())
		ctx := t.Context()
		name := strings.Repeat("a", 255)
		target := strings.Repeat("é", 127) + "z"
		input := func(value string) *execenv.ContentReference {
			t.Helper()
			ref, err := env.UploadProjectionContent(ctx, fence, strings.NewReader(value))
			if err != nil {
				t.Fatal(err)
			}
			return &ref
		}
		if _, err := env.InitializeProjection(ctx, execenv.ProjectionInitialization{Fence: fence, MutationID: "init"}); err != nil {
			t.Fatal(err)
		}
		apply := func(id string, from uint64, mutations ...execenv.ProjectionMutation) {
			t.Helper()
			for i := range mutations {
				mutations[i].JournalCursor = from + uint64(i) + 1
				mutations[i].Kind = execenv.ProjectionFile
			}
			if _, err := env.ApplyProjection(ctx, execenv.ProjectionApply{
				Fence: fence, MutationID: id, FromWorkspaceCursor: from,
				ThroughWorkspaceCursor: from + uint64(len(mutations)), Mutations: mutations,
			}); err != nil {
				t.Fatalf("%s: %v", id, err)
			}
		}
		apply("create", 0,
			execenv.ProjectionMutation{EntryID: "source", Operation: execenv.ProjectionCreate, Path: name, ResultingContentVersion: "v1", Content: input("first")},
			execenv.ProjectionMutation{EntryID: "target", Operation: execenv.ProjectionCreate, Path: target, ResultingContentVersion: "v1", Content: input("second")},
		)
		apply("replace", 2, execenv.ProjectionMutation{
			EntryID: "source", Operation: execenv.ProjectionWrite, Path: name,
			ExpectedContentVersion: "v1", ResultingContentVersion: "v2", Content: input("new"),
		})
		apply("move", 3,
			execenv.ProjectionMutation{EntryID: "target", Operation: execenv.ProjectionDelete, Path: target, ExpectedContentVersion: "v1"},
			execenv.ProjectionMutation{EntryID: "source", Operation: execenv.ProjectionMove, Path: name, DestinationPath: target, ExpectedContentVersion: "v2"},
		)
		r, err := env.ReadFile(ctx, target, 0)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil || string(b) != "new" {
			t.Fatalf("read moved file: %q, %v", b, err)
		}
		apply("delete", 5, execenv.ProjectionMutation{EntryID: "source", Operation: execenv.ProjectionDelete, Path: target, ExpectedContentVersion: "v2"})
		if _, err := env.ReadFile(ctx, target, 0); !errors.Is(err, execenv.ErrNotFound) {
			t.Fatalf("read deleted file = %v", err)
		}
		if execenv.ValidatePath(target+"x") == nil {
			t.Fatal("accepted a filename above 255 bytes")
		}
	})

}
