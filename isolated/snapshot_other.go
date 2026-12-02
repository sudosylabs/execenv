//go:build !linux

package isolated

import "os"

func replaceSnapshot(stage, dest string) error {
	return os.Rename(stage, dest)
}
