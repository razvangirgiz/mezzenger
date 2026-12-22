package live

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
)

func TestTwoServersOneLiveLock(t *testing.T) {
	dir := t.TempDir()
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	t.Cleanup(cancelA)
	t.Cleanup(cancelB)

	var liveA, liveB atomic.Bool
	started := make(chan string, 2)
	start := func(name string, flag *atomic.Bool) func(context.Context) (func(), error) {
		return func(context.Context) (func(), error) {
			if !flag.CompareAndSwap(false, true) {
				t.Errorf("%s started live twice", name)
			}
			if liveA.Load() && liveB.Load() {
				t.Errorf("both servers are live")
			}
			started <- name
			return func() { flag.Store(false) }, nil
		}
	}
	go MaintainLive(ctxA, dir, 15*time.Millisecond, start("a", &liveA), nil)
	go MaintainLive(ctxB, dir, 15*time.Millisecond, start("b", &liveB), nil)

	var first string
	select {
	case first = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no server took the live lock")
	}
	select {
	case other := <-started:
		t.Fatalf("server %s started live while %s held the lock", other, first)
	case <-time.After(60 * time.Millisecond):
	}
	if first == "a" {
		if !liveA.Load() || liveB.Load() {
			t.Fatalf("owner flags a=%v b=%v", liveA.Load(), liveB.Load())
		}
		cancelA()
	} else {
		if !liveB.Load() || liveA.Load() {
			t.Fatalf("owner flags a=%v b=%v", liveA.Load(), liveB.Load())
		}
		cancelB()
	}

	var second string
	select {
	case second = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not take over after the lock was released")
	}
	if second == first {
		t.Fatalf("same server restarted live: %s", second)
	}
	info, err := os.Stat(LockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode %v", info.Mode().Perm())
	}
}

func TestMaintainLiveRetriesWhileHoldingLock(t *testing.T) {
	dir := t.TempDir()
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	t.Cleanup(cancelA)
	t.Cleanup(cancelB)

	var n atomic.Int32
	started := make(chan struct{})
	aUp := make(chan struct{})
	bUp := make(chan struct{})
	go MaintainLive(ctxA, dir, 20*time.Millisecond, func(context.Context) (func(), error) {
		if n.Add(1) == 1 {
			close(started)
		}
		if n.Load() < 3 {
			return nil, errors.New("temporary open failure")
		}
		close(aUp)
		return func() {}, nil
	}, nil)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("owner did not attempt to start")
	}
	go MaintainLive(ctxB, dir, 15*time.Millisecond, func(context.Context) (func(), error) {
		close(bUp)
		return func() {}, nil
	}, nil)
	select {
	case <-aUp:
	case <-time.After(2 * time.Second):
		t.Fatalf("owner starts=%d", n.Load())
	}
	select {
	case <-bUp:
		t.Fatal("follower started while the owner was retrying")
	case <-time.After(80 * time.Millisecond):
	}
	if got := n.Load(); got != 3 {
		t.Fatalf("starts=%d", got)
	}
	cancelA()
	select {
	case <-bUp:
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not take over")
	}
}

func TestMaintainLiveDoesNotRetryRejectedSession(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var n atomic.Int32
	entered := make(chan struct{})
	var once sync.Once
	go MaintainLive(ctx, dir, 15*time.Millisecond, func(context.Context) (func(), error) {
		n.Add(1)
		once.Do(func() { close(entered) })
		return nil, fmt.Errorf("rejected: %w", httpclient.ErrTokenInvalidated)
	}, nil)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("start was not called")
	}
	time.Sleep(80 * time.Millisecond)
	if got := n.Load(); got != 1 {
		t.Fatalf("starts=%d", got)
	}
	if _, err := TryLock(dir); !errors.Is(err, ErrLiveLocked) {
		t.Fatalf("lock: %v", err)
	}
	cancel()
	waitLockFree(t, dir)
}

// A rejected session waits for a new login, and a live one is replaced by it.
func TestMaintainLiveStartsAgainAfterANewLogin(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	login := make(chan struct{})
	started := make(chan int32, 4)
	var n, released atomic.Int32
	go MaintainLive(ctx, dir, 15*time.Millisecond, func(context.Context) (func(), error) {
		i := n.Add(1)
		started <- i
		if i == 1 {
			return nil, fmt.Errorf("rejected: %w", httpclient.ErrTokenInvalidated)
		}
		return func() { released.Add(1) }, nil
	}, func(ctx context.Context) bool {
		select {
		case <-login:
			return true
		case <-ctx.Done():
			return false
		}
	})
	for want := int32(1); want <= 3; want++ {
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("start %d, want %d", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("start %d did not happen", want)
		}
		if _, err := TryLock(dir); !errors.Is(err, ErrLiveLocked) {
			t.Fatalf("the lock was given up between logins: %v", err)
		}
		if want < 3 {
			login <- struct{}{}
		}
	}
	if got := released.Load(); got != 1 {
		t.Fatalf("released %d clients before the third start, want 1", got)
	}
	cancel()
	waitLockFree(t, dir)
	if got := released.Load(); got != 2 {
		t.Fatalf("released %d clients, want 2", got)
	}
}

func TestMaintainLiveCancelDuringRetryReleasesLock(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	var once sync.Once
	go MaintainLive(ctx, dir, time.Second, func(context.Context) (func(), error) {
		once.Do(func() { close(entered) })
		return nil, errors.New("temporary open failure")
	}, nil)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("start was not called")
	}
	cancel()
	waitLockFree(t, dir)
}

func waitLockFree(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lock, err := TryLock(dir)
		if err == nil {
			if relErr := lock.Release(); relErr != nil {
				t.Fatal(relErr)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("lock was not released")
}

func TestLockFree(t *testing.T) {
	dir := t.TempDir()
	if free, err := LockFree(dir); err != nil || !free {
		t.Fatalf("missing lock file: free=%v err=%v", free, err)
	}
	lock, err := TryLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if free, err := LockFree(dir); err != nil || free {
		t.Fatalf("held lock: free=%v err=%v", free, err)
	}
	if err = lock.Release(); err != nil {
		t.Fatal(err)
	}
	if free, err := LockFree(dir); err != nil || !free {
		t.Fatalf("released lock: free=%v err=%v", free, err)
	}
	again, err := TryLock(dir)
	if err != nil {
		t.Fatalf("probe kept the lock: %v", err)
	}
	_ = again.Release()
}
