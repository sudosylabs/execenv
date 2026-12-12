//go:build linux

package isolated

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// bindReadOnly makes dst a read-only view of src. Two steps: a bind mount
// ignores MS_RDONLY until it is remounted.
func bindReadOnly(src, dst string) error {
	if err := unix.Mount(src, dst, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	if err := unix.Mount("", dst, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
		_ = unix.Unmount(dst, unix.MNT_DETACH)
		return err
	}
	return nil
}

// setTapOwner lets the jailed, unprivileged monitor open a persistent tap
// the host created as root.
func setTapOwner(dev string, uid int) error {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq(dev)
	if err != nil {
		return err
	}
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		return err
	}
	if err := unix.IoctlSetInt(fd, unix.TUNSETOWNER, uid); err != nil {
		return err
	}
	return unix.IoctlSetInt(fd, unix.TUNSETGROUP, uid)
}

// killJailed kills every process whose real uid is in the jail range. The
// supervisor changes credentials before exec, which clears the parent-death
// signal, so a monitor can outlive a crashed daemon; this is how a restarted
// host reclaims it.
//
// It waits (bounded) for them to exit so their taps and jail files are no
// longer held open when cleanup continues.
func killJailed(pool *jailUIDs, keep map[int]bool) error {
	deadline := time.Now().Add(3 * time.Second)
	for {
		count, err := signalJailed(pool, keep)
		if err != nil || count == 0 {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("waiting for %d stale jail monitors to exit", count)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// signalJailed pins and rechecks the UID of each stale monitor before signaling.
func signalJailed(pool *jailUIDs, keep map[int]bool) (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	found := 0
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		file := filepath.Join("/proc", entry.Name(), "status")
		uid, err := readUID(file)
		if gone(err) {
			continue
		}
		if err != nil {
			return found, err
		}
		if !pool.contains(uid) || keep[uid] {
			continue
		}
		start, err := processStart(pid)
		if gone(err) {
			continue
		}
		if err != nil {
			return found, err
		}
		fd, err := openVerifiedPID(pid, start, func(pid int) (uint64, error) {
			currentUID, err := readUID(file)
			if err != nil {
				return 0, err
			}
			if currentUID != uid {
				return 0, os.ErrProcessDone
			}
			return processStart(pid)
		})
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return found, err
		}
		found++
		err = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
		_ = unix.Close(fd)
		if err != nil && !errors.Is(err, unix.ESRCH) {
			return found, err
		}
	}
	return found, nil
}

func procUID(status string) (int, bool) {
	uid, err := readUID(status)
	return uid, err == nil
}
func readUID(status string) (int, error) {
	f, err := os.Open(status)
	if errors.Is(err, os.ErrNotExist) {
		return 0, os.ErrProcessDone
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		line := scan.Text()
		if strings.HasPrefix(line, "State:") && strings.Contains(line, "Z (zombie)") {
			return 0, os.ErrProcessDone
		}
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, unix.EIO
		}
		uid, err := strconv.Atoi(fields[1])
		return uid, err
	}
	return 0, unix.EIO
}

// removeJailCgroups removes the empty per-jail cgroups the supervisor may
// have created under its exec-file-named parent.
func removeJailCgroups(execName string) {
	for _, root := range []string{"/sys/fs/cgroup", "/sys/fs/cgroup/cpu", "/sys/fs/cgroup/memory", "/sys/fs/cgroup/pids"} {
		parent := filepath.Join(root, execName)
		entries, err := os.ReadDir(parent)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), "g") && len(entry.Name()) == 25 {
				_ = unix.Rmdir(filepath.Join(parent, entry.Name()))
			}
		}
	}
}
