package live

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// openWithRaw opens a store and a second connection used to inject write
// failures with triggers.
func openWithRaw(t *testing.T) (*store.Store, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "x.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	raw, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return st, raw
}

type redialCounter struct {
	n atomic.Int32
}

func (r *redialCounter) Reconnect() error { return nil }
func (r *redialCounter) ForceRedial()     { r.n.Add(1) }

// A write that fails for a moment (SQLITE_BUSY) is retried in process, so
// the message is stored and acknowledged without waiting for a resend.
func TestTransientStoreFailureIsRetriedInProcess(t *testing.T) {
	st, raw := openWithRaw(t)
	if _, err := raw.Exec(`CREATE TRIGGER busy BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'database is locked'); END`); err != nil {
		t.Fatal(err)
	}
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	dialer := &redialCounter{}
	s.SetDialer(dialer)
	s.persistBackoff = []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond}
	s.redialAfter = time.Millisecond
	go func() {
		time.Sleep(60 * time.Millisecond)
		_, _ = raw.Exec(`DROP TRIGGER busy`)
	}()
	if !s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", "t1")) {
		t.Fatal("message not acknowledged after the write recovered")
	}
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = 't1'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored %d: %v", n, err)
	}
	time.Sleep(20 * time.Millisecond)
	if dialer.n.Load() != 0 {
		t.Fatal("redialed although the message was stored")
	}
}

// A message that still cannot be stored is not acknowledged, and the socket
// is redialed soon after, once for a burst of failures, so the server resends
// it. A later failure waits for the redial gap instead of redialing again.
func TestUnstoredMessageSchedulesOneRedial(t *testing.T) {
	st, raw := openWithRaw(t)
	if _, err := raw.Exec(`CREATE TRIGGER broken BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	dialer := &redialCounter{}
	s.SetDialer(dialer)
	s.persistBackoff = []time.Duration{time.Millisecond}
	s.redialAfter = 30 * time.Millisecond
	for _, id := range []string{"t1", "t2"} {
		if s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", id)) {
			t.Fatalf("%s acknowledged although it was not stored", id)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for dialer.n.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if dialer.n.Load() != 1 {
		t.Fatalf("redials %d, want 1", dialer.n.Load())
	}
	if s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", "t3")) {
		t.Fatal("t3 acknowledged")
	}
	time.Sleep(100 * time.Millisecond)
	if dialer.n.Load() != 1 {
		t.Fatalf("redialed again inside the gap: %d", dialer.n.Load())
	}
}

// ForceRedial hands the Connect handler a Disconnected event, which starts
// Syncer's dial loop.
func TestE2EEForceRedialUsesConnectHandler(t *testing.T) {
	got := make(chan any, 1)
	e := &E2EE{logger: zerolog.Nop(), handler: func(raw any) bool {
		got <- raw
		return true
	}}
	e.ForceRedial()
	select {
	case raw := <-got:
		if _, ok := raw.(*events.Disconnected); !ok {
			t.Fatalf("%T", raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no disconnect event")
	}
	closed := &E2EE{logger: zerolog.Nop()}
	closed.Disconnect()
	if !closed.closed.Load() {
		t.Fatal("Disconnect did not mark the client closed")
	}
}

// One file that is gone for good does not finalise an album whose other file
// only hit a network error: the download stays pending with a backoff.
func TestAlbumPermanentAndTransientPartStaysPending(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		return []*Media{{Data: []byte("jpeg"), Mime: "image/jpeg", Kind: "image", Ordinal: 0}},
			joinParts(fmt.Errorf("part 1 is larger than %d bytes", maxMediaBytes),
				fmt.Errorf("part 2: download media: %w", whatsmeow.ErrMediaDownloadFailedWith404),
				fmt.Errorf("part 3: %w", errors.New("connection reset by peer")))
	}), t.TempDir())
	s.HandleEvent(photoEvent("al1"))
	d := waitDownload(t, st, "fb:live:222", "al1", func(d store.MediaDownload) bool { return d.Attempts == 1 })
	if d.State != store.DownloadPending || d.NextAttempt <= time.Now().UnixMilli() || !strings.Contains(d.LastError, "saved 1 file(s)") {
		t.Fatalf("album with a transient part finalised: %+v", d)
	}
}

func TestMediaFinalStatePerPart(t *testing.T) {
	tooLarge := fmt.Errorf("part 0 is larger than %d bytes", maxMediaBytes)
	gone := fmt.Errorf("part 1: download media: %w", whatsmeow.ErrMediaDownloadFailedWith410)
	reset := fmt.Errorf("part 2: %w", errors.New("connection reset by peer"))
	hash := fmt.Errorf("part 0: download media: %w", whatsmeow.ErrInvalidMediaSHA256)
	hmac := fmt.Errorf("part 0: download media: %w", whatsmeow.ErrInvalidMediaHMAC)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"all too large", joinParts(tooLarge, tooLarge), store.DownloadFailed},
		{"too large and expired", joinParts(tooLarge, gone), store.DownloadExpired},
		{"too large and transient", joinParts(tooLarge, reset), ""},
		{"expired and transient", joinParts(gone, reset), ""},
		{"single expired", gone, store.DownloadExpired},
		{"plaintext hash mismatch", hash, store.DownloadFailed},
		{"hmac mismatch", joinParts(hmac), store.DownloadFailed},
		{"message parse error", joinParts(permanentError{errGalleryTruncated}), store.DownloadFailed},
		{"write error after a permanent part", joinParts(joinParts(tooLarge), errors.New("disk full")), ""},
	} {
		if got := mediaFinalState(tc.err); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := joinParts(tooLarge, reset).Error(); got != errors.Join(tooLarge, reset).Error() {
		t.Fatalf("message changed: %q", got)
	}
}

// A plaintext hash mismatch is not retried: the same bytes come back every
// time.
func TestHashMismatchIsFailedWithoutRetry(t *testing.T) {
	st := testStore(t)
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		return nil, joinParts(fmt.Errorf("part 0: download media: %w", whatsmeow.ErrInvalidMediaSHA256))
	}), t.TempDir())
	s.HandleEvent(photoEvent("h1"))
	d := waitDownload(t, st, "fb:live:222", "h1", func(d store.MediaDownload) bool { return d.State != store.DownloadPending })
	if d.State != store.DownloadFailed || d.Attempts != 1 {
		t.Fatalf("hash mismatch: %+v", d)
	}
}

type downMedia struct {
	calls atomic.Int32
}

func (m *downMedia) Ready() bool { return false }
func (m *downMedia) DownloadMedia(context.Context, *events.FBMessage) ([]*Media, error) {
	m.calls.Add(1)
	return nil, ErrNotReady
}

// While the encrypted socket is down, a stored encrypted download is put
// back without taking a slot or counting an attempt.
func TestEncryptedDownloadSkipsSlotWhileSocketDown(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	media := &downMedia{}
	s.SetMedia(media, t.TempDir())
	// Both slots are taken: a job that waited for one would never finish.
	s.mediaSem <- struct{}{}
	s.mediaSem <- struct{}{}
	s.HandleEvent(photoEvent("d1"))
	waitIdle(t, s)
	d, err := st.Download(ctx, "fb:live:222", "d1")
	if err != nil || d.State != store.DownloadPending || d.Attempts != 0 || d.NextAttempt <= time.Now().UnixMilli() {
		t.Fatalf("socket down: %+v %v", d, err)
	}
	if media.calls.Load() != 0 {
		t.Fatalf("download ran with the socket down: %d", media.calls.Load())
	}
}

// After the syncer stops, no download or retry loop joins the wait group, and
// WaitMedia also waits for the retry loop to exit.
func TestNoDownloadAddedAfterStop(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	var calls atomic.Int32
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		calls.Add(1)
		return nil, errors.New("unexpected")
	}), t.TempDir())
	s.StartMediaRetry()
	if s.WaitMedia(20 * time.Millisecond) {
		t.Fatal("WaitMedia ignored the running retry loop")
	}
	cancel()
	if !s.WaitMedia(5 * time.Second) {
		t.Fatal("retry loop did not stop")
	}
	s.enqueueMedia("c", "m", mediaJob{tracked: false, load: func(context.Context) ([]*Media, error) {
		calls.Add(1)
		return nil, nil
	}})
	s.StartMediaRetry()
	s.mediaMu.Lock()
	busy := len(s.mediaBusy)
	s.mediaMu.Unlock()
	if busy != 0 || !s.WaitMedia(10*time.Millisecond) || calls.Load() != 0 {
		t.Fatalf("work added after stop: busy=%d calls=%d", busy, calls.Load())
	}
}

type captureLog struct {
	mu    *sync.Mutex
	lines *[]string
}

func (c captureLog) add(msg string, args []any) {
	c.mu.Lock()
	*c.lines = append(*c.lines, fmt.Sprintf(msg, args...))
	c.mu.Unlock()
}
func (c captureLog) Warnf(msg string, args ...any)  { c.add(msg, args) }
func (c captureLog) Errorf(msg string, args ...any) { c.add(msg, args) }
func (c captureLog) Infof(msg string, args ...any)  { c.add(msg, args) }
func (c captureLog) Debugf(msg string, args ...any) { c.add(msg, args) }
func (c captureLog) Sub(string) waLog.Logger        { return c }

// whatsmeow's media download warnings carry the signed URL; the logger
// mezzenger hands it strips the URL and keeps the rest.
func TestWhatsmeowLogRedactsMediaURL(t *testing.T) {
	var lines []string
	var log waLog.Logger = redactURLLogger{captureLog{mu: &sync.Mutex{}, lines: &lines}}
	err := errors.New(`Get "https://mmg.whatsapp.net/v/t62.7118-24/x.enc?ccb=11-4&oh=SECRET&oe=1&_nc_sid=5e03e0": EOF`)
	log.Warnf("Failed to download media: %s, trying with next host...", err)
	log.Sub("Client").Errorf("Failed to download media due to network error: %v, retrying in %s...", err, time.Second)
	if len(lines) != 2 {
		t.Fatalf("lines %q", lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "SECRET") || strings.Contains(line, "mmg.whatsapp.net") || !strings.Contains(line, "<url>") || !strings.Contains(line, "Failed to download media") {
			t.Fatalf("not redacted: %q", line)
		}
	}
}
