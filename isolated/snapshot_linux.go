//go:build linux

package isolated

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func replaceSnapshot(stage, dest string) error {
	err := os.Rename(stage, dest)
	if !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EEXIST) {
		return err
	}
	// The caller removes stage after publication. An exchange keeps the
	// previous pair reachable until the completed pair takes its place.
	return unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, dest, unix.RENAME_EXCHANGE)
}
