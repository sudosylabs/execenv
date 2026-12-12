//go:build unix

package journal

import (
	"os"
	"syscall"
)

// Chown can also clear set-id mode bits. Put back both when unwinding
// ownership on an existing seed or an adopted guest directory.
func restoreOwnership(name string, before os.FileInfo) error {
	after, err := os.Lstat(name)
	if err != nil {
		return err
	}
	old, now := before.Sys().(*syscall.Stat_t), after.Sys().(*syscall.Stat_t)
	if old.Uid != now.Uid || old.Gid != now.Gid {
		if err := os.Lchown(name, int(old.Uid), int(old.Gid)); err != nil {
			return err
		}
	}
	if before.Mode()&os.ModeSymlink == 0 && (before.Mode() != after.Mode() || before.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0) {
		return os.Chmod(name, before.Mode())
	}
	return nil
}
