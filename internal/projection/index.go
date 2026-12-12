package projection

import (
	"path"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/tree"
)

// workingTree owns one mutable view of the batch. Build the child index
// on the first subtree operation, and the identity index on the first
// overwrite. Plain writes require neither. All views use the same path
// transitions, including the logical-only side of confirmation echoes.
type workingTree[T any] struct {
	nodes     map[string]T
	children  map[string]map[string]struct{}
	locations map[string]string
	identity  func(T) string
}

func (w *workingTree[T]) indexChild(name string) {
	parent := path.Dir(name)
	if w.children[parent] == nil {
		w.children[parent] = make(map[string]struct{})
	}
	w.children[parent][name] = struct{}{}
}

func (w *workingTree[T]) subtree(name string) []string {
	if _, ok := w.nodes[name]; !ok {
		return nil
	}
	if w.children == nil {
		w.children = make(map[string]map[string]struct{})
		for key := range w.nodes {
			w.indexChild(key)
		}
	}
	names := []string{name}
	for i := 0; i < len(names); i++ {
		for child := range w.children[names[i]] {
			names = append(names, child)
		}
	}
	return names
}

func (w *workingTree[T]) location(id string) string {
	if w.locations == nil {
		w.locations = make(map[string]string, len(w.nodes))
		for name, node := range w.nodes {
			w.locations[w.identity(node)] = name
		}
	}
	return w.locations[id]
}

func (w *workingTree[T]) remove(name string) {
	if w.locations != nil {
		delete(w.locations, w.identity(w.nodes[name]))
	}
	if w.children != nil {
		parent := path.Dir(name)
		delete(w.children[parent], name)
		if len(w.children[parent]) == 0 {
			delete(w.children, parent)
		}
	}
	delete(w.nodes, name)
}

func (w *workingTree[T]) set(name string, node T) {
	if w.locations != nil {
		if old, ok := w.nodes[name]; ok {
			delete(w.locations, w.identity(old))
		}
		w.locations[w.identity(node)] = name
	}
	if w.children != nil {
		w.indexChild(name)
	}
	w.nodes[name] = node
}

// advance applies an already validated delta. A move preserves each
// descendant's identity. No mutation escapes this private view on error.
func (w *workingTree[T]) advance(m tree.Mutation, value T) error {
	if m.Overwrite || m.Op == tree.OpDelete {
		for _, name := range w.subtree(m.Path) {
			w.remove(name)
		}
	}
	switch m.Op {
	case tree.OpCreate, tree.OpReplace:
		w.set(m.Path, value)
	case tree.OpMove:
		for _, name := range w.subtree(m.From) {
			dest, err := tree.Rebase(name, m.From, m.Path)
			if err != nil {
				return err
			}
			if _, ok := w.nodes[dest]; ok {
				return execenv.ErrConflict
			}
			node := w.nodes[name]
			w.remove(name)
			w.set(dest, node)
		}
	case tree.OpDelete:
	default:
		return execenv.ErrInvalid
	}
	return nil
}
