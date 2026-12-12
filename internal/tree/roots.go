package tree

import (
	"strings"

	"github.com/sudosylabs/execenv"
)

// Roots describes affected subtrees. Membership costs at most one lookup
// per component, independent of the number of mutations in the batch.
type Roots map[string]struct{}

func (r Roots) Add(names ...string) {
	for _, name := range names {
		if name != "" {
			r[name] = struct{}{}
		}
	}
}

func (r Roots) Contains(name string) bool {
	for len(r) > 0 {
		if _, ok := r[name]; ok {
			return true
		}
		i := strings.LastIndexByte(name, '/')
		if i < 0 {
			break
		}
		name = name[:i]
	}
	return false
}

// Roots includes both ends of a move, even if a later mutation moves
// either endpoint again.
func (b Batch) Roots() Roots {
	roots := make(Roots, len(b.Mutations))
	for _, m := range b.Mutations {
		roots.Add(m.Path, m.From)
	}
	return roots
}

// Rebase validates the resulting path of a node moved with its subtree.
func Rebase(name, from, to string) (string, error) {
	dest := to + strings.TrimPrefix(name, from)
	return dest, execenv.ValidatePath(dest)
}
