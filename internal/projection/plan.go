package projection

import (
	"maps"
	"path"
	"strings"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/guesttree"
	"github.com/sudosylabs/execenv/internal/tree"
)

type step struct {
	node     Node
	mutation tree.Mutation
	echo     bool
	// cursor is the mutation's journal cursor.
	cursor uint64
}

// Plan validates actual guest identities and bytes for every non-echo mutation
// against its position in the consecutive journal, before any disk write.
// An overwriting mutation instead replaces what the guest left on its path.
type Plan struct {
	before map[string]Node
	steps  []step
	result *planResult
}

// planResult is what the commit reports back for the receipt.
type planResult struct{ discarded []uint64 }

// Overwrite is one overwriting mutation: the journal cursor it has and the
// path whose subtree it replaces.
type Overwrite struct {
	JournalCursor uint64
	Path          string
}

// Overwrites lists the plan's overwriting mutations in journal order.
func (p Plan) Overwrites() []Overwrite {
	var out []Overwrite
	for _, step := range p.steps {
		if step.mutation.Overwrite && !step.echo {
			out = append(out, Overwrite{JournalCursor: step.cursor, Path: step.mutation.Path})
		}
	}
	return out
}

// Discard records, in order, the retained observations the commit
// discarded; the receipt lists them.
func (p Plan) Discard(sequences []uint64) {
	if p.result != nil {
		p.result.discarded = sequences
	}
}

type Prepared struct {
	Tree  tree.Snapshot
	Guest *guesttree.Snapshot
	Batch tree.Batch
}

func (p Plan) Prepare(actual *guesttree.Snapshot) (Prepared, error) {
	if actual == nil {
		return Prepared{}, execenv.ErrConflict
	}
	baseline := workingTree[Node]{nodes: maps.Clone(p.before), identity: func(n Node) string { return n.Identity }}
	current := workingTree[guesttree.Node]{nodes: maps.Clone(actual.Nodes), identity: func(n guesttree.Node) string { return n.Identity }}
	var batch tree.Batch
	for _, delta := range p.steps {
		m := delta.mutation
		if !delta.echo {
			if err := checkActual(&current, &baseline, m); err != nil {
				return Prepared{}, err
			}
			value := guesttree.Node{Identity: delta.node.Identity, Kind: delta.node.Kind, Content: delta.node.Content}
			if err := current.advance(m, value); err != nil {
				return Prepared{}, err
			}
			batch.Mutations = append(batch.Mutations, m)
		}
		// An echo advances the caller's baseline but must leave any later
		// guest edits and identities untouched.
		if err := baseline.advance(m, delta.node); err != nil {
			return Prepared{}, err
		}
	}
	return Prepared{Tree: physicalTree(current.nodes, baseline.nodes), Guest: &guesttree.Snapshot{Nodes: current.nodes}, Batch: batch}, nil
}

func physicalTree(nodes map[string]guesttree.Node, baseline map[string]Node) tree.Snapshot {
	result := make(tree.Snapshot, len(nodes))
	for name, node := range nodes {
		kind := nodeKind(node.Kind)
		version := execenv.Version("")
		if kind == tree.KindFile {
			version = "guest"
			if expected, ok := baseline[name]; ok && sameActual(node, expected) {
				version = expected.Version
			}
		}
		result[name] = tree.Node{Kind: kind, Version: version, Content: node.Content}
	}
	return result
}
func sameActual(actual guesttree.Node, expected Node) bool {
	return actual.Identity == expected.Identity && actual.Kind == expected.Kind && actual.Content == expected.Content
}
func under(name, root string) bool { return name == root || strings.HasPrefix(name, root+"/") }

// checkActual compares only the affected paths. A missing destination
// parent must be rejected before publication, including for overwrites.
func checkActual(actual *workingTree[guesttree.Node], baseline *workingTree[Node], m tree.Mutation) error {
	if parent := path.Dir(m.Path); parent != "." {
		if node, ok := actual.nodes[parent]; !ok || node.Kind != execenv.ProjectionDirectory {
			return execenv.ErrConflict
		}
	}
	if m.Overwrite {
		// No projected identity can cross the replacement boundary.
		for _, name := range baseline.subtree(m.Path) {
			location := actual.location(baseline.nodes[name].Identity)
			if location != "" && !under(location, m.Path) {
				return execenv.ErrConflict
			}
		}
		for _, name := range actual.subtree(m.Path) {
			location := baseline.location(actual.nodes[name].Identity)
			if location != "" && !under(location, m.Path) {
				return execenv.ErrConflict
			}
		}
		return nil
	}
	if m.Op == tree.OpCreate || m.Op == tree.OpMove {
		if _, ok := actual.nodes[m.Path]; ok {
			return execenv.ErrConflict
		}
		if m.Op == tree.OpCreate {
			return nil
		}
	}
	source := m.Path
	if m.Op == tree.OpMove {
		source = m.From
	}
	if !sameActual(actual.nodes[source], baseline.nodes[source]) {
		return execenv.ErrConflict
	}
	if m.Kind == tree.KindDirectory {
		expected := baseline.subtree(source)
		if len(actual.subtree(source)) != len(expected) {
			return execenv.ErrConflict
		}
		for _, name := range expected {
			if !sameActual(actual.nodes[name], baseline.nodes[name]) {
				return execenv.ErrConflict
			}
		}
	}
	return nil
}
