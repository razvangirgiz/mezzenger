package live

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/types/events"
)

func TestLastLiveSyncSurvivesDisconnect(t *testing.T) {
	path := StatusPath(filepath.Join(t.TempDir(), "session.json"))
	tracker := NewStatusTracker(path)
	tracker.Set(StatusConnected, "")
	before, err := ReadStatus(path)
	if err != nil || !before.LastSync.IsZero() {
		t.Fatalf("connecting alone must not record a sync: %+v, %v", before, err)
	}
	tracker.RecordSync()
	tracker.Set(StatusDisconnected, "offline")
	after := NewStatusTracker(path).Snapshot()
	if after.LastSync.IsZero() || after.State != StatusDisconnected {
		t.Fatalf("last inbound write should be visible after reopening: %+v", after)
	}
}

func TestStatusExpiresOnceAndClearsOnConnect(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, statusFileName)
	tracker := NewStatusTracker(path)

	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	tracker.Observe(&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut})
	tracker.Observe(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut})
	tracker.Observe(&events.Disconnected{})
	if strings.Count(buf.String(), "WARN live session expired") != 1 {
		t.Fatalf("warn log:\n%s", buf.String())
	}
	snap, err := ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusExpired || !snap.Expired || snap.Detail == "" {
		t.Fatalf("after logout: %+v", snap)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v", info.Mode().Perm())
	}

	tracker.Observe(&events.Connected{})
	snap = tracker.Snapshot()
	if snap.State != StatusConnected || snap.Expired {
		t.Fatalf("after connect: %+v", snap)
	}
	if strings.Count(buf.String(), "WARN live session expired") != 1 {
		t.Fatalf("second warn:\n%s", buf.String())
	}
}

func TestReplacementIsNotStickyExpiry(t *testing.T) {
	state, detail, ok := ExpiryDetail(&events.StreamReplaced{})
	if !ok || state != StatusDisconnected || detail != replacedByAnother {
		t.Fatalf("stream replaced: state=%s detail=%q ok=%v", state, detail, ok)
	}
	if !ReplacementLogout(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut}, true) {
		t.Fatal("401 after a socket was up should be replacement")
	}
	if ReplacementLogout(&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}, true) {
		t.Fatal("401 during connect is expiry")
	}
	if ReplacementLogout(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut}, false) {
		t.Fatal("401 before the first connect is expiry")
	}

	path := filepath.Join(t.TempDir(), statusFileName)
	tracker := NewStatusTracker(path)
	tracker.Observe(&events.StreamReplaced{})
	snap := tracker.Snapshot()
	if snap.Expired || snap.State != StatusDisconnected || snap.Detail != replacedByAnother {
		t.Fatalf("tracker: %+v", snap)
	}
	file, err := ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if file.Expired || file.Detail != replacedByAnother || file.PID != os.Getpid() {
		t.Fatalf("file: %+v", file)
	}
	tracker.Set(StatusDisconnected, "socket disconnected")
	snap = tracker.Snapshot()
	if snap.State != StatusDisconnected || snap.Detail != "socket disconnected" || snap.Expired {
		t.Fatalf("replacement stuck: %+v", snap)
	}

	tracker.Observe(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut})
	tracker.Set(StatusDisconnected, "socket disconnected")
	snap = tracker.Snapshot()
	if snap.State != StatusExpired || !snap.Expired {
		t.Fatalf("logout did not stick: %+v", snap)
	}
}

func TestSyncerRecordsExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), statusFileName)
	syncer := NewSyncer(nil, nil, 1, "me", nil, nil, zerolog.Nop())
	syncer.SetStatusTracker(NewStatusTracker(path))
	if !syncer.HandleEvent(&events.CATRefreshError{Error: errors.New("token refresh failed")}) {
		t.Fatal("event was not acknowledged")
	}
	connected, expired, since := syncer.LiveStatus()
	if connected || !expired || since.IsZero() {
		t.Fatalf("memory status: connected=%v expired=%v since=%s", connected, expired, since)
	}
	snap, err := ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Expired || snap.Detail == "" {
		t.Fatalf("status file: %+v", snap)
	}
	syncer.HandleEvent(&events.Connected{})
	connected, expired, _ = syncer.LiveStatus()
	if !connected || expired {
		t.Fatalf("cleared memory: connected=%v expired=%v", connected, expired)
	}
	snap, err = ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusConnected || snap.Expired {
		t.Fatalf("cleared file: %+v", snap)
	}
}

func TestStatusHeartbeatDoesNotMoveSince(t *testing.T) {
	path := filepath.Join(t.TempDir(), statusFileName)
	tracker := NewStatusTracker(path)
	tracker.Set(StatusConnected, "")
	since := tracker.Snapshot().Since
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.startHeartbeat(ctx, 10*time.Millisecond)

	deadline := time.Now().Add(time.Second)
	var snap Snapshot
	var err error
	for time.Now().Before(deadline) {
		snap, err = ReadStatus(path)
		if err != nil {
			t.Fatal(err)
		}
		if snap.Heartbeat.After(since) && snap.State == StatusConnected {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !snap.Heartbeat.After(since) || snap.State != StatusConnected {
		t.Fatalf("heartbeat: %+v", snap)
	}
	if !snap.Since.Equal(since) {
		t.Fatalf("since moved from %s to %s", since, snap.Since)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}

	tracker.StopHeartbeat()
	tracker.Set(StatusDisconnected, "shutting down")
	downSince := tracker.Snapshot().Since
	tracker.beat()
	snap = tracker.Snapshot()
	if snap.State != StatusDisconnected || snap.Detail != "shutting down" || !snap.Since.Equal(downSince) {
		t.Fatalf("beat after shutdown: %+v", snap)
	}
	file, err := ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if file.State != StatusDisconnected || file.Detail != "shutting down" {
		t.Fatalf("file after shutdown: %+v", file)
	}
}

func TestReadStatusIgnoresStaleConnected(t *testing.T) {
	path := filepath.Join(t.TempDir(), statusFileName)
	dead := deadPID(t)
	now := time.Date(2026, 10, 27, 16, 20, 0, 0, time.UTC)
	fresh := now.Add(-time.Second)
	old := now.Add(-StatusStaleAfter - time.Second)

	writeStatusFile(t, path, statusFile{State: StatusConnected, Since: fresh, Heartbeat: fresh, PID: dead})
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := readStatusAt(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusDisconnected || snap.Expired || !strings.Contains(snap.Detail, "not running") {
		t.Fatalf("dead pid: %+v", snap)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("ReadStatus rewrote the file")
	}

	writeStatusFile(t, path, statusFile{State: StatusConnected, Since: fresh, Heartbeat: fresh, PID: os.Getpid()})
	snap, err = readStatusAt(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusConnected || snap.Expired {
		t.Fatalf("live pid: %+v", snap)
	}

	writeStatusFile(t, path, statusFile{State: StatusConnected, Since: old, Heartbeat: old, PID: os.Getpid()})
	snap, err = readStatusAt(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusDisconnected || !strings.Contains(snap.Detail, "no heartbeat") {
		t.Fatalf("old heartbeat: %+v", snap)
	}

	writeStatusFile(t, path, statusFile{State: StatusConnected, Since: old, PID: os.Getpid()})
	snap, err = readStatusAt(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusConnected {
		t.Fatalf("missing heartbeat should stay connected while the pid is alive: %+v", snap)
	}

	writeStatusFile(t, path, statusFile{State: StatusConnecting, Since: fresh, Heartbeat: fresh, PID: dead})
	snap, err = readStatusAt(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusDisconnected {
		t.Fatalf("stale connecting: %+v", snap)
	}

	writeStatusFile(t, path, statusFile{State: StatusExpired, Detail: "logged out", Since: old, Heartbeat: old, PID: dead})
	snap, err = readStatusAt(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusExpired || !snap.Expired || snap.Detail != "logged out" {
		t.Fatalf("expired must stick: %+v", snap)
	}

	tracker := NewStatusTracker(path)
	if tracker.Snapshot().State != StatusExpired {
		t.Fatalf("restart forgot expiry: %+v", tracker.Snapshot())
	}
	tracker.Set(StatusConnecting, "")
	if tracker.Snapshot().State != StatusExpired {
		t.Fatalf("connecting cleared expiry: %+v", tracker.Snapshot())
	}
}

func TestReadStatusTrustsRawFileWithoutHeartbeat(t *testing.T) {
	path := filepath.Join(t.TempDir(), statusFileName)
	body := []byte(`{"state":"connected","since":"2026-10-27T16:00:00Z","pid":` + strconv.Itoa(os.Getpid()) + "}\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusConnected || !snap.Heartbeat.IsZero() || snap.PID != os.Getpid() {
		t.Fatalf("%+v", snap)
	}

	deadBody := []byte(`{"state":"connected","since":"2026-10-27T16:00:00Z","pid":` + strconv.Itoa(deadPID(t)) + "}\n")
	if err = os.WriteFile(path, deadBody, 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err = ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StatusDisconnected || !strings.Contains(snap.Detail, "not running") {
		t.Fatalf("dead pid without heartbeat: %+v", snap)
	}
}

func writeStatusFile(t *testing.T, path string, file statusFile) {
	t.Helper()
	if err := writeStatus(path, file); err != nil {
		t.Fatal(err)
	}
}

func deadPID(t *testing.T) int {
	t.Helper()
	for pid := 3_000_000; pid < 3_100_000; pid++ {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return pid
		}
	}
	t.Fatal("no unused pid")
	return 0
}

func TestStatusRecordsWhenMessagesCanBeMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), statusFileName)
	// off moves the last sign of life into the past, as a stopped server does.
	off := func(d time.Duration) *StatusTracker {
		tracker := NewStatusTracker(path)
		tracker.Set(StatusConnected, "")
		tracker.Set(StatusDisconnected, "shutting down")
		tracker.lastUp = tracker.lastUp.Add(-d)
		tracker.beat()
		return NewStatusTracker(path) // the next process
	}
	first := NewStatusTracker(path)
	first.NoteNewDevice()
	first.Set(StatusConnected, "")
	if gaps := first.Snapshot().Gaps; len(gaps) != 0 {
		t.Fatalf("the first login lost nothing: %+v", gaps)
	}

	tracker := off(20 * time.Minute)
	tracker.Set(StatusConnecting, "")
	tracker.Set(StatusConnected, "")
	if gaps := tracker.Snapshot().Gaps; len(gaps) != 0 {
		t.Fatalf("the same device got the waiting messages: %+v", gaps)
	}

	tracker = off(20 * time.Minute)
	tracker.Set(StatusExpired, "cookies rejected")
	tracker = NewStatusTracker(path)
	tracker.NoteNewDevice()
	tracker.beat()
	tracker = NewStatusTracker(path) // stopped before the new device connected
	tracker.Set(StatusConnected, "")
	gaps := tracker.Snapshot().Gaps
	if len(gaps) != 1 || !gaps[0].NewDevice || gaps[0].To.Sub(gaps[0].From).Round(time.Minute) != 20*time.Minute {
		t.Fatalf("new device: %+v", gaps)
	}

	tracker = off(3 * time.Hour)
	tracker.Set(StatusConnected, "")
	// A computer that slept: still connected, but no heartbeat for hours.
	tracker.lastUp = tracker.lastUp.Add(-2 * time.Hour)
	tracker.beat()
	snap, err := ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Gaps) != 3 || snap.Gaps[1].NewDevice || snap.Gaps[2].NewDevice || time.Since(snap.LastUp) > time.Minute {
		t.Fatalf("gaps: %+v", snap)
	}

	for range maxGaps + 5 {
		tracker.lastUp = tracker.lastUp.Add(-2 * time.Hour)
		tracker.beat()
	}
	if n := len(tracker.Snapshot().Gaps); n != maxGaps {
		t.Fatalf("kept %d gaps", n)
	}
}

func TestStatusFromBeforeGapsWereRecorded(t *testing.T) {
	path := filepath.Join(t.TempDir(), statusFileName)
	beat := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	for _, tc := range []struct {
		state string
		gaps  int
	}{{StatusConnected, 1}, {StatusExpired, 0}} {
		if err := writeStatus(path, statusFile{State: tc.state, Since: beat, Heartbeat: beat, PID: 99999999}); err != nil {
			t.Fatal(err)
		}
		tracker := NewStatusTracker(path)
		tracker.Set(StatusConnected, "")
		if gaps := tracker.Snapshot().Gaps; len(gaps) != tc.gaps || tc.gaps == 1 && !gaps[0].From.Equal(beat) {
			t.Fatalf("%s: %+v", tc.state, gaps)
		}
	}
}
