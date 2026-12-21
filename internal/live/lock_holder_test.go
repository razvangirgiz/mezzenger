package live

import (
	"os"
	"syscall"
	"testing"
)

func TestLockHolderSeesFlock(t *testing.T) {
	if _, err := os.Stat("/proc/locks"); err != nil {
		t.Skip("/proc/locks is not available")
	}
	dir := t.TempDir()
	held, pid, err := LockHolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	if held || pid != 0 {
		t.Fatalf("before lock: held=%v pid=%d", held, pid)
	}

	lock, err := TryLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	held, pid, err = LockHolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !held || pid != os.Getpid() {
		t.Fatalf("while locked: held=%v pid=%d", held, pid)
	}
	if err = lock.Release(); err != nil {
		t.Fatal(err)
	}
	held, pid, err = LockHolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	if held {
		t.Fatalf("after release: pid %d still holds the lock", pid)
	}
}

func TestLockHolderRereadsAListThatMissedTheLock(t *testing.T) {
	dir := t.TempDir()
	lock, err := TryLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	info, err := os.Stat(LockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	id := flockID(info.Sys().(*syscall.Stat_t))
	other := "1: POSIX  ADVISORY  WRITE 7 " + id + " 0 EOF\n2: FLOCK  ADVISORY  WRITE 8 00:00:1 0 EOF\n3: FLOCK  ADVISORY  READ 9 " + id + " 0 EOF\n"
	ours := other + "4: FLOCK  ADVISORY  WRITE 42 " + id + " 0 EOF\n"
	for _, tc := range []struct {
		name  string
		lists []string
		pid   int
		reads int
	}{
		{"first read", []string{ours}, 42, 1},
		{"missed once", []string{other, ours}, 42, 2},
		{"missed twice", []string{other, "", ours}, 42, 3},
		{"free", []string{other, other, other, ours}, 0, 3},
	} {
		reads := 0
		held, pid, err := lockHolder(dir, func() ([]byte, error) {
			reads++
			return []byte(tc.lists[reads-1]), nil
		})
		if err != nil || held != (tc.pid > 0) || pid != tc.pid || reads != tc.reads {
			t.Errorf("%s: held=%v pid=%d reads=%d err=%v", tc.name, held, pid, reads, err)
		}
	}
	if _, _, err := lockHolder(dir, func() ([]byte, error) { return nil, os.ErrNotExist }); err == nil {
		t.Error("an unreadable list must be reported, not taken for a free lock")
	}
}
