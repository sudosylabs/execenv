package ctl

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Logical bytes include the active catalog, rollback artifacts, saved-grant
// dependencies, and in-progress replacement. Count shared kernels once per
// catalog generation so changing hardlinks to copies cannot evade the cap.
const defaultCatalogBytes = 64 << 30

var errCatalogFull = errors.New("catalog_bytes exhausted, release unused images or raise the host catalog limit")

type catalogBudget struct{ remaining int64 }

func availableCatalogBytes(dir string, limit int64) (*catalogBudget, error) {
	if limit == 0 {
		limit = defaultCatalogBytes
	}
	err := filepath.WalkDir(dir, func(path string, ent fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !ent.Type().IsRegular() || ent.Name() == ownershipFile {
			return nil
		}
		info, err := ent.Info()
		if err != nil {
			return err
		}
		if info.Size() > limit {
			return errCatalogFull
		}
		limit -= info.Size()
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return &catalogBudget{limit}, nil
}

type catalogWriter struct {
	dst    io.Writer
	budget *catalogBudget
}

func (w catalogWriter) Write(data []byte) (int, error) {
	if w.budget == nil {
		return w.dst.Write(data)
	}
	if int64(len(data)) > w.budget.remaining {
		return 0, errCatalogFull
	}
	n, err := w.dst.Write(data)
	w.budget.remaining -= int64(n)
	return n, err
}
