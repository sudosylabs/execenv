//go:build linux || darwin

package isolated

import (
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func snapshotAvailable(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	size := int64(st.Bsize)
	if size <= 0 {
		return 0, os.ErrInvalid
	}
	if uint64(st.Bavail) > uint64(math.MaxInt64/size) {
		return math.MaxInt64, nil
	}
	return int64(st.Bavail) * size, nil
}

func fileIdentity(info os.FileInfo) (snapshotFileID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return snapshotFileID{}, false
	}
	return snapshotFileID{uint64(st.Dev), uint64(st.Ino)}, true
}
