package live

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	// LiveLockRetry is how often a process that does not hold the live client
	// tries the lock again. The kernel drops the lock when the holder exits.
	LiveLockRetry = 30 * time.Second

	liveLockName = "live.lock"
)

// ErrLiveLocked is returned when another process holds the live client.
var ErrLiveLocked = errors.New("live lock held by another instance")

// LockPath is the exclusive lock file in the data directory.
func LockPath(dir string) string {
	return filepath.Join(dir, liveLockName)
}

// FileLock is an exclusive flock. Closing the file, or the process exiting,
// releases it. The file is left in place so the next opener locks the same inode.
type FileLock struct {
	f *os.File
}

// TryLock takes an exclusive non-blocking flock on dir/live.lock.
func TryLock(dir string) (*FileLock, error) {
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := LockPath(dir)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0o600); err != nil {
		f.Close()
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrLiveLocked
		}
		return nil, err
	}
	return &FileLock{f: f}, nil
}

// LockFree reports whether nobody holds dir/live.lock. It is the fallback
// where LockHolder cannot read /proc/locks (macOS). It takes the lock without
// blocking and drops it at once, so a holder racing for it in that instant
// gets ErrLiveLocked and tries again on its next retry. A lock held by this
// process through another file is reported as held. A missing file is free.
func LockFree(dir string) (bool, error) {
	if dir == "" {
		dir = "."
	}
	f, err := os.Open(LockPath(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return false, nil
		}
		return false, err
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return true, nil
}

// Release unlocks and closes the file.
func (l *FileLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	cerr := l.f.Close()
	l.f = nil
	if err != nil {
		return err
	}
	return cerr
}

// MaintainLive runs start while this process holds dir/live.lock.
// A process that finds the lock taken waits and tries again, so it can take
// over after the holder exits. start's release runs before the lock is given
// up. A transient start error keeps the lock and retries, so another process
// does not open a second Messenger client against the same failure. A session
// Facebook has rejected is not retried until renewed returns true, which means
// the owner logged in again; a live client is then replaced too. renewed
// blocks, and returns false when ctx ends. Nil never renews. The lock is still
// released when ctx ends, and the kernel drops it if this process crashes.
func MaintainLive(ctx context.Context, dir string, retry time.Duration, start func(context.Context) (func(), error), renewed func(context.Context) bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if retry <= 0 {
		retry = LiveLockRetry
	}
	if renewed == nil {
		renewed = func(ctx context.Context) bool {
			<-ctx.Done()
			return false
		}
	}
	waiting := false
	for {
		if ctx.Err() != nil {
			return
		}
		lock, err := TryLock(dir)
		if err != nil {
			if errors.Is(err, ErrLiveLocked) {
				if !waiting {
					log.Printf("live: another instance holds %s; archive only", LockPath(dir))
					waiting = true
				}
			} else {
				log.Printf("live: lock %s: %v", LockPath(dir), err)
			}
			if !wait(ctx, retry) {
				return
			}
			continue
		}
		if waiting {
			log.Printf("live: took over %s", LockPath(dir))
		}
		holdLive(ctx, retry, start, renewed)
		_ = lock.Release()
		return
	}
}

// holdLive runs start, and again after each renewed login, until ctx ends.
func holdLive(ctx context.Context, retry time.Duration, start func(context.Context) (func(), error), renewed func(context.Context) bool) {
	for ctx.Err() == nil {
		var release func()
		var err error
		if start != nil {
			release, err = start(ctx)
		}
		switch {
		case err == nil:
			again := renewed(ctx)
			if release != nil {
				release()
			}
			if !again {
				return
			}
			log.Print("live: new login found, connecting with it")
		case ctx.Err() != nil:
			return
		case permanentLiveStart(err):
			if !renewed(ctx) {
				return
			}
			log.Print("live: new login found, connecting with it")
		default:
			log.Printf("live: start failed, retrying in %s: %v", retry, err)
			if !wait(ctx, retry) {
				return
			}
		}
	}
}

// permanentLiveStart is a failure that will not succeed by dialing again.
// The holder keeps the lock so a second process does not log in too.
func permanentLiveStart(err error) bool {
	return SessionRejected(err)
}
