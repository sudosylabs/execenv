package guesttree

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/sudosylabs/execenv"
)

// physicalKey names one physical node without holding it open.
type physicalKey string

// physicalIdentity is the node's file handle, which on ext4 carries the
// inode's generation: a deleted file's inode number reused by a new file
// gets a new handle. On filesystems without handles, require a birth
// timestamp as well as device and inode. Inode numbers alone can be
// reused immediately. The fallback is limited by timestamp precision.
func physicalIdentity(full string, info os.FileInfo) (physicalKey, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode().IsRegular() && stat.Nlink > 1 {
		return "", execenv.ErrLagged
	}
	if stat.Nlink == 0 {
		// The listing raced an unlink. Even a successful probe at this
		// name would identify a replacement.
		return "", os.ErrNotExist
	}
	if handle, _, err := unix.NameToHandleAt(unix.AT_FDCWD, full, 0); err == nil {
		return physicalKey(fmt.Sprintf("h%d:%x", handle.Type(), handle.Bytes())), nil
	}
	return birthIdentity(full, stat)
}

func birthIdentity(full string, stat *syscall.Stat_t) (physicalKey, error) {
	var sx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, full, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_BTIME, &sx); err != nil {
		return "", err
	}
	if sx.Mask&unix.STATX_INO == 0 {
		return "", execenv.ErrLagged
	}
	if sx.Ino != stat.Ino || unix.Mkdev(sx.Dev_major, sx.Dev_minor) != uint64(stat.Dev) {
		return "", os.ErrNotExist
	}
	if sx.Mask&unix.STATX_BTIME == 0 {
		return "", execenv.ErrLagged
	}
	return physicalKey(fmt.Sprintf("i%d:%d:%d.%09d", stat.Dev, stat.Ino, sx.Btime.Sec, sx.Btime.Nsec)), nil
}
