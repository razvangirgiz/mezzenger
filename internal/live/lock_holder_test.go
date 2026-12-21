package live

import (
	"os"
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
