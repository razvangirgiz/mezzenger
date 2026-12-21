package live

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// LockHolder reports the pid that holds an exclusive flock on dir/live.lock.
// It does not take the lock. held is false when the file is missing or no
// writer holds it. An error means the holder could not be checked, usually
// because /proc/locks is unavailable.
func LockHolder(dir string) (held bool, pid int, err error) {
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
	data, err := os.ReadFile("/proc/locks")
	if err != nil {
		return false, 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		// 1: FLOCK ADVISORY WRITE <pid> <major:minor:inode> 0 EOF
		if len(fields) < 6 || fields[1] != "FLOCK" || fields[3] != "WRITE" {
			continue
		}
		if fields[5] != want {
			continue
		}
		holder, conv := strconv.Atoi(fields[4])
		if conv != nil || holder <= 0 {
			continue
		}
		return true, holder, nil
	}
	return false, 0, nil
}

// flockID is the major:minor:inode key the kernel prints in /proc/locks.
// os.Stat's Dev uses the glibc dev_t layout, not the kernel's.
func flockID(stat *syscall.Stat_t) string {
	dev := uint64(stat.Dev)
	major := ((dev >> 8) & 0xfff) | ((dev >> 32) &^ 0xfff)
	minor := (dev & 0xff) | ((dev >> 12) &^ 0xff)
	return fmt.Sprintf("%02x:%02x:%d", major, minor, stat.Ino)
}
