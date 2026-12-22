package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow/types/events"
)

// replacedByAnother is the status detail when Facebook drops this socket
// because another client connected with the same session. It is not cookie expiry.
const replacedByAnother = "replaced by another instance"

const (
	StatusOff          = "off"
	StatusConnecting   = "connecting"
	StatusConnected    = "connected"
	StatusDisconnected = "disconnected"
	StatusExpired      = "expired"

	statusFileName = "live-status.json"

	// HeartbeatInterval is how often the lock holder rewrites live-status.json
	// without changing the state. StatusStaleAfter is how old that timestamp
	// can be before a reader treats connected or connecting as disconnected.
	// A dead pid is stale immediately. A missing heartbeat is trusted while
	// the pid is still running, so an older writer keeps working.
	HeartbeatInterval = 15 * time.Second
	StatusStaleAfter  = 45 * time.Second
)

const (
	// gapMin is how long live must have been off before the pause is recorded.
	// Encrypted messages wait on the server for this device, but plain group
	// messages do not: only the newest ones come with the inbox page.
	gapMin = time.Hour
	// gapMinNewDevice is the same after a new encrypted device was registered.
	// Messages sent to the old device never reach the new one.
	gapMinNewDevice = time.Minute
	maxGaps         = 20
)

// Gap is a time when live was off and messages can be missing.
type Gap struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// NewDevice means the encrypted messages from then were not received.
	NewDevice bool `json:"new_device,omitempty"`
}

// Snapshot is the live session state a poller can read. Expired stays true
// until a later Connected event. There is no network callback.
type Snapshot struct {
	State     string
	Detail    string
	Since     time.Time
	Heartbeat time.Time
	LastSync  time.Time
	// LastUp is the last time the live socket was known to be connected.
	LastUp time.Time
	// Gaps are the recorded pauses, oldest first.
	Gaps      []Gap
	NewDevice bool
	Path      string
	PID       int
	Expired   bool
}

type statusFile struct {
	State     string     `json:"state"`
	Detail    string     `json:"detail,omitempty"`
	Since     time.Time  `json:"since"`
	Heartbeat time.Time  `json:"heartbeat,omitempty"`
	LastSync  *time.Time `json:"last_sync,omitempty"`
	LastUp    *time.Time `json:"last_connected,omitempty"`
	Gaps      []Gap      `json:"gaps,omitempty"`
	NewDevice bool       `json:"new_device,omitempty"`
	PID       int        `json:"pid,omitempty"`
}

// StatusPath is live-status.json next to the session or database file.
func StatusPath(sessionOrDB string) string {
	return filepath.Join(filepath.Dir(sessionOrDB), statusFileName)
}

// ReadStatus reads the status file. A missing file is state off.
// connected and connecting are reported as disconnected when the owner pid
// is not running, or when heartbeat is set and older than StatusStaleAfter.
// The file is left as the owner wrote it. expired is never rewritten here.
func ReadStatus(path string) (Snapshot, error) {
	return readStatusAt(path, time.Now())
}

func readStatusAt(path string, now time.Time) (Snapshot, error) {
	out := Snapshot{State: StatusOff, Path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var file statusFile
	if err = json.Unmarshal(data, &file); err != nil {
		return out, err
	}
	if file.State == "" {
		file.State = StatusOff
	}
	out.State = file.State
	out.Detail = file.Detail
	out.Since = file.Since
	out.Heartbeat = file.Heartbeat
	if file.LastSync != nil {
		out.LastSync = *file.LastSync
	}
	if file.LastUp != nil {
		out.LastUp = *file.LastUp
	} else if file.State == StatusConnected {
		out.LastUp = file.Heartbeat // written before last_connected existed
	}
	out.Gaps = file.Gaps
	out.NewDevice = file.NewDevice
	out.PID = file.PID
	out.Expired = file.State == StatusExpired
	if stale, detail := staleLiveState(file, now); stale {
		out.State = StatusDisconnected
		out.Detail = detail
		out.Expired = false
	}
	return out, nil
}

// staleLiveState reports a connected or connecting file whose owner is gone
// or has stopped updating heartbeat. expired and disconnected are not stale.
func staleLiveState(file statusFile, now time.Time) (bool, string) {
	if file.State != StatusConnected && file.State != StatusConnecting {
		return false, ""
	}
	if file.PID > 0 && !pidAlive(file.PID) {
		return true, fmt.Sprintf("owner pid %d is not running", file.PID)
	}
	if !file.Heartbeat.IsZero() && now.Sub(file.Heartbeat) > StatusStaleAfter {
		if file.PID > 0 {
			return true, fmt.Sprintf("no heartbeat from pid %d", file.PID)
		}
		return true, "no heartbeat"
	}
	return false, ""
}

// pidAlive reports whether pid is a current process. A zombie still counts
// as alive; the heartbeat age catches that. EPERM means it exists and is
// owned by someone else.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// StatusTracker writes live-status.json. It is safe for concurrent events.
type StatusTracker struct {
	path      string
	mu        sync.Mutex
	state     string
	detail    string
	since     time.Time
	heartbeat time.Time
	lastSync  time.Time
	lastUp    time.Time
	gaps      []Gap
	newDevice bool
	pid       int
	hbCancel  context.CancelFunc
	hbDone    chan struct{}
	onChange  func(prev, state, detail string)
}

// OnChange runs fn after each recorded change of state, outside the lock.
func (t *StatusTracker) OnChange(fn func(prev, state, detail string)) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.onChange = fn
	t.mu.Unlock()
}

// NewStatusTracker loads an existing file so a process restart does not forget
// that the session is expired. The pid written from now on is this process.
func NewStatusTracker(path string) *StatusTracker {
	t := &StatusTracker{path: path, state: StatusOff, pid: os.Getpid()}
	if snap, err := ReadStatus(path); err == nil {
		t.state = snap.State
		t.detail = snap.Detail
		t.since = snap.Since
		t.heartbeat = snap.Heartbeat
		t.lastSync = snap.LastSync
		t.lastUp = snap.LastUp
		t.gaps = snap.Gaps
		t.newDevice = snap.NewDevice
	}
	return t
}

// Snapshot returns the state currently stored.
func (t *StatusTracker) Snapshot() Snapshot {
	if t == nil {
		return Snapshot{State: StatusOff}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return Snapshot{
		State:     t.state,
		Detail:    t.detail,
		Since:     t.since,
		Heartbeat: t.heartbeat,
		LastSync:  t.lastSync,
		LastUp:    t.lastUp,
		Gaps:      slices.Clone(t.gaps),
		NewDevice: t.newDevice,
		Path:      t.path,
		PID:       t.pid,
		Expired:   t.state == StatusExpired,
	}
}

// StartHeartbeat rewrites the status file on HeartbeatInterval until ctx ends
// or StopHeartbeat runs. since and the state stay as Set left them.
func (t *StatusTracker) StartHeartbeat(ctx context.Context) {
	t.startHeartbeat(ctx, HeartbeatInterval)
}

func (t *StatusTracker) startHeartbeat(ctx context.Context, every time.Duration) {
	if t == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if every <= 0 {
		every = HeartbeatInterval
	}
	t.mu.Lock()
	if t.hbCancel != nil {
		t.mu.Unlock()
		return
	}
	hctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	t.hbCancel = cancel
	t.hbDone = done
	t.mu.Unlock()
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-ticker.C:
				func() {
					defer Recover("status heartbeat")
					t.beat()
				}()
			}
		}
	}()
}

// StopHeartbeat waits until the heartbeat goroutine has finished its current write.
func (t *StatusTracker) StopHeartbeat() {
	if t == nil {
		return
	}
	t.mu.Lock()
	cancel := t.hbCancel
	done := t.hbDone
	t.hbCancel = nil
	t.hbDone = nil
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (t *StatusTracker) beat() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.path == "" || t.state == "" || t.state == StatusOff {
		return
	}
	t.heartbeat = time.Now().UTC()
	if t.state == StatusConnected {
		t.markUp(t.heartbeat)
	}
	if err := writeStatus(t.path, t.file()); err != nil {
		log.Printf("WARN live status file: %v", err)
	}
}

func (t *StatusTracker) file() statusFile {
	file := statusFile{
		State:     t.state,
		Detail:    t.detail,
		Since:     t.since,
		Heartbeat: t.heartbeat,
		Gaps:      t.gaps,
		NewDevice: t.newDevice,
		PID:       t.pid,
	}
	if !t.lastSync.IsZero() {
		lastSync := t.lastSync
		file.LastSync = &lastSync
	}
	if !t.lastUp.IsZero() {
		lastUp := t.lastUp
		file.LastUp = &lastUp
	}
	return file
}

// RecordSync records a successful write from an inbound live stream. It does
// not infer coverage from a socket heartbeat or from a message's timestamp.
// Flush the first observation now; subsequent ones ride the heartbeat.
func (t *StatusTracker) RecordSync() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	first := t.lastSync.IsZero()
	if now := time.Now().UTC(); now.After(t.lastSync) {
		t.lastSync = now
	}
	if first && t.path != "" {
		if err := writeStatus(t.path, t.file()); err != nil {
			log.Printf("WARN live status file: %v", err)
		}
	}
}

// NoteNewDevice records that a new encrypted device was registered. Until it
// connects, encrypted messages reach neither the old device nor this one.
func (t *StatusTracker) NoteNewDevice() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.newDevice = true
}

// markUp records that the socket is up at now. The time since it was last
// known to be up is kept as a gap if messages can be missing from it. That
// includes a computer that slept while the socket still counted as connected.
// The caller holds the lock.
func (t *StatusTracker) markUp(now time.Time) {
	// The monotonic clock stands still while the computer sleeps.
	now = now.Round(0)
	off := now.Sub(t.lastUp)
	if !t.lastUp.IsZero() && (off >= gapMin || t.newDevice && off >= gapMinNewDevice) {
		t.gaps = append(t.gaps, Gap{From: t.lastUp, To: now, NewDevice: t.newDevice})
		if len(t.gaps) > maxGaps {
			t.gaps = slices.Clone(t.gaps[len(t.gaps)-maxGaps:])
		}
	}
	t.newDevice = false
	t.lastUp = now
}

// Set records a new state. Expired sticks until state is connected. The
// warning log fires only on the transition into expired.
func (t *StatusTracker) Set(state, detail string) {
	if t == nil || state == "" {
		return
	}
	t.mu.Lock()
	prev, notify := t.set(state, detail)
	t.mu.Unlock()
	if notify != nil {
		notify(prev, state, detail)
	}
}

// set records the change under the lock. It returns the previous state and
// the change hook, nil when nothing changed.
func (t *StatusTracker) set(state, detail string) (string, func(prev, state, detail string)) {
	if t.state == StatusExpired && state != StatusConnected {
		if state != StatusExpired || detail == t.detail {
			return "", nil
		}
	}
	if state == t.state && detail == t.detail {
		return "", nil
	}
	prev := t.state
	entered := state == StatusExpired && t.state != StatusExpired
	replaced := detail == replacedByAnother && t.detail != detail
	now := time.Now().UTC()
	if state == StatusConnected || t.state == StatusConnected {
		t.markUp(now)
	}
	t.state = state
	t.detail = detail
	t.since = now
	t.heartbeat = now
	if err := writeStatus(t.path, t.file()); err != nil {
		log.Printf("WARN live status file: %v", err)
	}
	if entered {
		log.Printf("WARN live session expired: %s", detail)
	}
	if replaced {
		log.Printf("WARN live session replaced by another instance")
	}
	return prev, t.onChange
}

// Observe applies one whatsmeow event to the status file.
func (t *StatusTracker) Observe(raw any) {
	state, detail, ok := ExpiryDetail(raw)
	if !ok {
		return
	}
	t.Set(state, detail)
}

func writeStatus(path string, file statusFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	if err = os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// ExpiryDetail classifies a whatsmeow event. Logged-out failures and a dead
// crypto auth token are expired. StreamReplaced is another client taking the
// same session: the state stays disconnected, with replacedByAnother, so the
// tracker does not stick. An outdated client and a temporary ban are not
// cookie expiry either, so they are ignored here.
func ExpiryDetail(raw any) (state, detail string, ok bool) {
	switch evt := raw.(type) {
	case *events.Connected:
		return StatusConnected, "", true
	case *events.Disconnected:
		return StatusDisconnected, "socket disconnected", true
	case *events.StreamReplaced:
		return StatusDisconnected, replacedByAnother, true
	case *events.LoggedOut:
		return StatusExpired, logoutDetail(evt), true
	case *events.ConnectFailure:
		if evt.Reason.IsLoggedOut() || evt.Reason == events.ConnectFailureCATExpired || evt.Reason == events.ConnectFailureCATInvalid {
			return StatusExpired, evt.Reason.String(), true
		}
		return "", "", false
	case *events.CATRefreshError:
		if evt != nil && evt.Error != nil {
			return StatusExpired, evt.Error.Error(), true
		}
		return StatusExpired, "crypto auth token refresh failed", true
	default:
		return "", "", false
	}
}

// ReplacementLogout reports a LoggedOut that means another client took the
// stream. hadSocket is true after this process has connected once. A 401
// during connect, before any socket was up, is still cookie expiry.
func ReplacementLogout(evt *events.LoggedOut, hadSocket bool) bool {
	return hadSocket && evt != nil && !evt.OnConnect && evt.Reason == events.ConnectFailureLoggedOut
}

func logoutDetail(evt *events.LoggedOut) string {
	if evt == nil {
		return "logged out"
	}
	if evt.OnConnect || evt.Reason != 0 {
		return evt.Reason.String()
	}
	return "logged out"
}
