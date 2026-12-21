package main

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestSendAllowed(t *testing.T) {
	t.Setenv("MEZZENGER_ALLOW_SEND", "")
	if sendAllowed(false) {
		t.Fatal("sending is on by default")
	}
	if !sendAllowed(true) {
		t.Fatal("flag did not opt in")
	}
	t.Setenv("MEZZENGER_ALLOW_SEND", "1")
	if !sendAllowed(false) {
		t.Fatal("MEZZENGER_ALLOW_SEND=1 did not opt in")
	}
	t.Setenv("MEZZENGER_ALLOW_SEND", "true")
	if sendAllowed(false) {
		t.Fatal("only 1 opts in, not true")
	}
	t.Setenv("MEZZENGER_ALLOW_SEND", "0")
	if sendAllowed(false) {
		t.Fatal("0 opted in")
	}
	t.Setenv("MEZZENGER_ALLOW_SEND", " 1 ")
	if !sendAllowed(false) {
		t.Fatal("padded 1 did not opt in")
	}
	for _, value := range []string{"yes", "on", "true", "TRUE", "2"} {
		t.Setenv("MEZZENGER_ALLOW_SEND", value)
		if sendAllowed(false) {
			t.Fatalf("%q opted in", value)
		}
	}
}

func TestPermissionProblems(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, "session.json")
	if err := os.WriteFile(private, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if problems := permissionProblems(private); len(problems) != 0 {
		t.Fatalf("private file: %v", problems)
	}
	shared := filepath.Join(dir, "e2ee.db")
	if err := os.WriteFile(shared, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o644); err != nil {
		t.Fatal(err)
	}
	problems := permissionProblems(shared)
	if len(problems) != 1 {
		t.Fatalf("shared file: %v", problems)
	}
	if problems := permissionProblems(filepath.Join(dir, "missing")); problems != nil {
		t.Fatalf("missing file: %v", problems)
	}
}

func TestShutdownFirstSignalCancelsSecondExits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 2)
	exited := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchShutdownSignals(ctx, cancel, sig, func(code int) { exited <- code })
	}()
	sig <- syscall.SIGTERM
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("first signal did not cancel")
	}
	select {
	case code := <-exited:
		t.Fatalf("exited on the first signal: %d", code)
	default:
	}
	sig <- syscall.SIGTERM
	select {
	case code := <-exited:
		if code != 1 {
			t.Fatalf("exit code %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("second signal did not exit")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watcher did not return")
	}
}

func TestShutdownReturnsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sig := make(chan os.Signal, 1)
	exited := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchShutdownSignals(ctx, cancel, sig, func(code int) { exited <- code })
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watcher did not return")
	}
	select {
	case code := <-exited:
		t.Fatalf("exit %d", code)
	default:
	}
}
