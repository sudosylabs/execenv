package projection

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/guesttree"
	"github.com/sudosylabs/execenv/internal/tree"
)

// Drive the indexed implementation with legal batches selected by a
// separate, flat map model. Check every identity, including descendants,
// after moves, replacements and reuse of a previously removed entry ID.
func FuzzProjectionTransitions(f *testing.F) {
	f.Add([]byte{0, 4, 8, 12, 16, 20, 24, 28, 32, 36, 40})
	f.Add([]byte{3, 7, 11, 15, 16, 17, 18, 19, 23, 27, 31})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		data = data[:min(len(data), execenv.MaxProjectionMutations)]
		s := New()
		fence := execenv.ProjectionFence{ExecutionGrantID: "grant", EnvironmentEpoch: "epoch", FenceRevision: 1}
		if _, err := s.Initialize(execenv.ProjectionInitialization{Fence: fence, MutationID: "init"}, func(tree.Tree) error { return nil }); err != nil {
			t.Fatal(err)
		}
		model := make(map[string]string)
		req := execenv.ProjectionApply{Fence: fence, MutationID: "batch", ThroughWorkspaceCursor: uint64(len(data))}
		recursive := true
		for i, op := range data {
			name := fmt.Sprintf("d%d", op%4)
			dest := fmt.Sprintf("d%d", (op+1)%4)
			m := execenv.ProjectionMutation{JournalCursor: uint64(i + 1), Kind: execenv.ProjectionDirectory, Path: name}
			switch {
			case model[name] == "":
				m.EntryID = fmt.Sprintf("id%d", i)
				m.Operation = execenv.ProjectionCreate
				model[name] = m.EntryID
			case op&4 != 0 && model[name+"/child"] == "":
				m.Path += "/child"
				m.EntryID = "child-" + model[name]
				m.Operation = execenv.ProjectionCreate
				model[m.Path] = m.EntryID
			case op&8 != 0 && model[dest] == "":
				m.EntryID = model[name]
				m.Operation = execenv.ProjectionMove
				m.DestinationPath = dest
				for key, id := range maps.Clone(model) {
					if key == name || strings.HasPrefix(key, name+"/") {
						delete(model, key)
						model[dest+strings.TrimPrefix(key, name)] = id
					}
				}
			default:
				if op&16 != 0 && model[name+"/child"] != "" {
					m.Path += "/child"
				}
				m.Operation = execenv.ProjectionDelete
				m.EntryID = model[m.Path]
				m.Recursive = &recursive
				m.Overwrite = op&32 != 0
				delete(model, m.Path)
				delete(model, m.Path+"/child")
			}
			req.Mutations = append(req.Mutations, m)
		}
		calls := 0
		commit := func(plan Plan) error {
			calls++
			prepared, err := plan.Prepare(&guesttree.Snapshot{Nodes: map[string]guesttree.Node{}})
			if err != nil {
				return err
			}
			want, err := tree.Apply(tree.Snapshot{}, prepared.Batch)
			if err != nil {
				return err
			}
			if !maps.Equal(want, prepared.Tree) || len(prepared.Tree) != len(model) {
				t.Fatal("physical plan diverged")
			}
			return nil
		}
		for range 2 {
			receipt, err := s.Apply(req, commit)
			if err != nil || calls != 1 || receipt.AppliedWorkspaceCursor != uint64(len(data)) || len(s.entryIDs) != len(model) {
				t.Fatalf("commit count %d, entries %d/%d, cursor %d: %v", calls, len(s.entryIDs), len(model), receipt.AppliedWorkspaceCursor, err)
			}
			for name, id := range model {
				if _, ok := s.entryIDs[id]; !ok || s.nodes[name].EntryID != id {
					t.Fatal("identity index diverged")
				}
			}
		}
	})
}
