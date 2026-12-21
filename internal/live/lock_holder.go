package live

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// lockReads is how many times in a row the lock has to be missing from
// /proc/locks before it counts as free. The kernel hands that list out in
// pieces, and a lock released elsewhere between two pieces can hide ours.
const lockReads = 3

// LockHolder reports the pid that holds an exclusive flock on dir/live.lock.
// It does not take the lock. held is false when the file is missing or no
// writer holds it. An error means the holder could not be checked, usually
// because /proc/locks is unavailable.
func LockHolder(dir string) (held bool, pid int, err error) {
	return lockHolder(dir, func() ([]byte, error) { return os.ReadFile("/proc/locks") })
}

func lockHolder(dir string, readLocks func() ([]byte, error)) (held bool, pid int, err error) {
	if dir == "" {
		dir = "."
	}
	info, err := os.Stat(LockPath(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, nil
		}
		return false, 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, 0, fmt.Errorf("live lock: stat has no device")
	}
	want := flockID(stat)
	for range lockReads {
		data, err := readLocks()
		if err != nil {
			return false, 0, err
		}
		if pid := flockWriter(string(data), want); pid > 0 {
			return true, pid, nil
		}
	}
	return false, 0, nil
}

// flockWriter returns the pid with an exclusive flock on the file id, or 0.
func flockWriter(locks, id string) int {
	for _, line := range strings.Split(locks, "\n") {
		fields := strings.Fields(line)
		// 1: FLOCK ADVISORY WRITE <pid> <major:minor:inode> 0 EOF
		if len(fields) < 6 || fields[1] != "FLOCK" || fields[3] != "WRITE" || fields[5] != id {
			continue
		}
		if holder, err := strconv.Atoi(fields[4]); err == nil && holder > 0 {
			return holder
		}
	}
	return 0
}

// flockID is the major:minor:inode key the kernel prints in /proc/locks.
// os.Stat's Dev uses the glibc dev_t layout, not the kernel's.
func flockID(stat *syscall.Stat_t) string {
	dev := uint64(stat.Dev)
	major := ((dev >> 8) & 0xfff) | ((dev >> 32) &^ 0xfff)
	minor := (dev & 0xff) | ((dev >> 12) &^ 0xff)
	return fmt.Sprintf("%02x:%02x:%d", major, minor, stat.Ino)
}
