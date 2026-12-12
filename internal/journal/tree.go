package journal

import (
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/content"
	"github.com/sudosylabs/execenv/internal/guesttree"
	"github.com/sudosylabs/execenv/internal/tree"
)

// A transaction keeps rollback entries on the same filesystem in private
// storage. Renaming a guest directory can never carry its backups with it.
type transaction struct {
	dir   string
	undos []func() error
}

// commitHome finishes ownership changes before dropping any originals.
// Only a proven rollback may return ErrQuota. A failed undo or cleanup
// makes the outcome uncertain and must leave the barrier closed.
func (j *Journal) commitHome(batch tree.Batch, roots []string) error {
	dir, err := os.MkdirTemp(j.store.Dir(), ".rollback-")
	if err != nil {
		return content.DiskError(err)
	}
	tx := transaction{dir: dir}
	for _, m := range batch.Mutations {
		if err = tx.apply(j.store, j.home, m); err != nil {
			break
		}
		if j.afterDisk != nil {
			if err = j.afterDisk(m); err != nil {
				break
			}
		}
	}
	if err == nil {
		err = j.ownTree(roots, &tx)
	}
	if err != nil {
		for _, undo := range slices.Backward(tx.undos) {
			if undo() != nil {
				// Leave private originals in place for teardown.
				return execenv.ErrUnavailable
			}
		}
	}
	if os.RemoveAll(dir) != nil {
		return execenv.ErrUnavailable
	}
	return content.DiskError(err)
}

func (tx *transaction) apply(store *content.Store, home string, mut tree.Mutation) error {
	full, err := execenv.ResolvePath(home, mut.Path)
	if err != nil {
		return err
	}
	switch mut.Op {
	case tree.OpCreate, tree.OpReplace:
		// A projected directory adopts an ignored guest directory unless
		// this is an explicit overwrite.
		if info, err := os.Lstat(full); err == nil && info.IsDir() && mut.Kind == tree.KindDirectory && !mut.Overwrite {
			return nil
		}
		if err := tx.stash(full); err != nil {
			return err
		}
		if mut.Kind == tree.KindDirectory {
			return os.Mkdir(full, 0o755)
		}
		// Copies are private too, including a partial copy on quota failure.
		tmp := filepath.Join(tx.dir, "next")
		if err := store.Place(mut.Content, tmp, 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, full)
	case tree.OpDelete:
		return tx.stash(full)
	case tree.OpMove:
		from, err := execenv.ResolvePath(home, mut.From)
		if err != nil {
			return err
		}
		if err := tx.stash(full); err != nil {
			return err
		}
		if err := os.Rename(from, full); err != nil {
			return err
		}
		tx.undos = append(tx.undos, func() error { return os.Rename(full, from) })
		return nil
	default:
		return execenv.ErrInvalid
	}
}

// stash records the inverse immediately, including for a failing placement.
func (tx *transaction) stash(name string) error {
	if _, err := os.Lstat(name); os.IsNotExist(err) {
		tx.undos = append(tx.undos, func() error { return os.RemoveAll(name) })
		return nil
	} else if err != nil {
		return err
	}
	saved := filepath.Join(tx.dir, strconv.Itoa(len(tx.undos)))
	if err := os.Rename(name, saved); err != nil {
		return err
	}
	tx.undos = append(tx.undos, func() error {
		if err := os.RemoveAll(name); err != nil {
			return err
		}
		return os.Rename(saved, name)
	})
	return nil
}

// reconcile builds one transaction for seed reconciliation. Preserve
// matching files, and remove a missing directory as a single subtree.
func reconcile(current *guesttree.Snapshot, next tree.Snapshot) tree.Batch {
	var batch tree.Batch
	for _, name := range slices.Sorted(maps.Keys(current.Nodes)) {
		if _, ok := next[name]; ok {
			continue
		}
		if parent := path.Dir(name); parent != "." && next[parent].Kind != tree.KindDirectory {
			continue
		}
		batch.Mutations = append(batch.Mutations, tree.Mutation{Op: tree.OpDelete, Path: name})
	}
	for _, name := range slices.Sorted(maps.Keys(next)) {
		want := next[name]
		if have, ok := current.Nodes[name]; ok {
			if want.Kind == tree.KindDirectory && have.Kind == execenv.ProjectionDirectory ||
				want.Kind == tree.KindFile && have.Kind == execenv.ProjectionFile && have.Content == want.Content {
				continue
			}
		}
		batch.Mutations = append(batch.Mutations, tree.Mutation{Op: tree.OpCreate, Kind: want.Kind, Content: want.Content, Path: name})
	}
	return batch
}
