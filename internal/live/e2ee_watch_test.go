package live

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

func TestKeepaliveStaleMatchesLibraryLimit(t *testing.T) {
	now := time.Now()
	limit := whatsmeow.KeepAliveMaxFailTime
	if keepaliveStale(now.Add(-limit), now, limit) {
		t.Fatal("a stall equal to the limit is not stale yet")
	}
	if !keepaliveStale(now.Add(-limit-time.Second), now, limit) {
		t.Fatal("a stall past the limit should force a redial")
	}
	if keepaliveStale(time.Time{}, now, limit) {
		t.Fatal("a zero last success is not a stall")
	}
	if keepaliveStale(now.Add(time.Second), now, limit) {
		t.Fatal("a future last success is not a stall")
	}
}

func TestNoteSocketGapWaitsForGrace(t *testing.T) {
	var since atomic.Int64
	start := time.Date(2026, 10, 27, 16, 0, 0, 0, time.UTC)
	if noteSocketGap(&since, true, false, start, socketWatchGrace) {
		t.Fatal("the first sample is only a mark")
	}
	if noteSocketGap(&since, true, false, start.Add(socketWatchGrace-time.Second), socketWatchGrace) {
		t.Fatal("inside the grace period")
	}
	if !noteSocketGap(&since, true, false, start.Add(socketWatchGrace), socketWatchGrace) {
		t.Fatal("grace elapsed")
	}
	if noteSocketGap(&since, true, true, start.Add(socketWatchGrace+time.Second), socketWatchGrace) {
		t.Fatal("an up socket should clear the gap")
	}
	if since.Load() != 0 {
		t.Fatalf("gap mark %d", since.Load())
	}
	if noteSocketGap(&since, false, false, start, socketWatchGrace) {
		t.Fatal("a down flag is not a hidden live socket")
	}
}

func TestForceRedialNotifiesOnce(t *testing.T) {
	e := &E2EE{logger: zerolog.Nop()}
	e.connected.Store(true)
	got := make(chan any, 2)
	handler := func(raw any) bool {
		got <- raw
		return true
	}
	e.forceRedial(handler)
	e.forceRedial(handler)
	select {
	case raw := <-got:
		if _, ok := raw.(*events.Disconnected); !ok {
			t.Fatalf("%T", raw)
		}
	case <-time.After(time.Second):
		t.Fatal("no disconnect event")
	}
	select {
	case raw := <-got:
		t.Fatalf("second event %T", raw)
	case <-time.After(40 * time.Millisecond):
	}
	if e.connected.Load() {
		t.Fatal("flag stayed up")
	}
	if !e.forcing.Load() {
		t.Fatal("forcing was cleared before Connected")
	}
}

func TestForceRedialStoppedWhileClosed(t *testing.T) {
	e := &E2EE{logger: zerolog.Nop()}
	e.closed.Store(true)
	e.connected.Store(true)
	e.forceRedial(func(any) bool {
		t.Fatal("shutdown redialed")
		return true
	})
	time.Sleep(30 * time.Millisecond)
	if !e.connected.Load() {
		t.Fatal("closed client cleared the flag")
	}
}

func TestForceRedialPanicCanRunAgain(t *testing.T) {
	e := &E2EE{logger: zerolog.Nop()}
	e.forceRedial(func(any) bool {
		panic("handler failed")
	})
	deadline := time.Now().Add(time.Second)
	for e.forcing.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if e.forcing.Load() {
		t.Fatal("panic left the stall latched")
	}
}
