package live

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// A reaction, edit or revoke whose write fails is not acknowledged, so
// whatsmeow sends no receipt and keeps the buffered plaintext for the resend.
// Before, only errors marked errNotPersisted held the ack back, and these
// paths returned plain errors.
func TestFailedReactionEditRevokeAreNotAcked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger string
		evt     *events.FBMessage
	}{
		{"reaction", `CREATE TRIGGER broken BEFORE INSERT ON reactions BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
			appEvent("222", "222", false, "Ana", reactionApp("m1", "👍"), "r1", 2000)},
		{"edit", `CREATE TRIGGER broken BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
			appEvent("222", "222", false, "Ana", editApp("m1", "edited", 2000), "e1", 2000)},
		{"revoke", `CREATE TRIGGER broken BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
			appEvent("222", "222", false, "Ana", revokeApp("m1"), "v1", 2000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, raw := openWithRaw(t)
			s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
			dialer := &redialCounter{}
			s.SetDialer(dialer)
			s.persistBackoff = []time.Duration{time.Millisecond}
			s.redialAfter = time.Millisecond
			if !s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", "m1")) {
				t.Fatal("setup message not stored")
			}
			if _, err := raw.Exec(tc.trigger); err != nil {
				t.Fatal(err)
			}
			if s.HandleEvent(tc.evt) {
				t.Fatalf("%s acknowledged although its write failed", tc.name)
			}
			waitRedials(t, dialer, 1)
			if _, err := raw.Exec(`DROP TRIGGER broken`); err != nil {
				t.Fatal(err)
			}
			// The resend after the redial is stored and acknowledged.
			if !s.HandleEvent(tc.evt) {
				t.Fatalf("%s resend not acknowledged", tc.name)
			}
		})
	}
}

// Writes cut short by the syncer's context ending are not acknowledged
// either: the message comes back on the next start. A read receipt is
// acknowledged by whatsmeow before the handler runs, so its failed write is
// only logged: HandleEvent returns true and does not redial for nothing.
func TestCanceledWriteIsNotAcked(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.persistBackoff = []time.Duration{time.Millisecond}
	cancel()
	for _, evt := range []any{
		appEvent("222", "222", false, "Ana", reactionApp("m1", "👍"), "r1", 2000),
		appEvent("222", "222", false, "Ana", editApp("m1", "x", 2000), "e1", 2000),
		textEvent("222", "222", false, "Ana", "hi", "t1"),
	} {
		if s.HandleEvent(evt) {
			t.Fatalf("%T acknowledged after the context ended", evt)
		}
	}
	if !s.HandleEvent(&events.Receipt{
		MessageSource: waTypes.MessageSource{Chat: waTypes.JID{User: "222", Server: waTypes.MessengerServer}, IsFromMe: true},
		Type:          waTypes.ReceiptTypeReadSelf, Timestamp: time.UnixMilli(3000),
	}) {
		t.Fatal("receipt not acknowledged; whatsmeow already acked it")
	}
}

// Read receipts and group notifications are acknowledged by whatsmeow before
// the handler runs (SynchronousAck is off), so a failed write cannot be
// resent: it is logged, HandleEvent returns true and no redial is scheduled.
func TestFailedReceiptWriteDoesNotRedial(t *testing.T) {
	st, raw := openWithRaw(t)
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	dialer := &redialCounter{}
	s.SetDialer(dialer)
	s.redialAfter = time.Millisecond
	if !s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", "m1")) {
		t.Fatal("setup message not stored")
	}
	if _, err := raw.Exec(`CREATE TRIGGER broken BEFORE UPDATE ON chats BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	receipt := &events.Receipt{
		MessageSource: waTypes.MessageSource{Chat: waTypes.JID{User: "222", Server: waTypes.MessengerServer}, IsFromMe: true},
		Type:          waTypes.ReceiptTypeReadSelf, Timestamp: time.UnixMilli(3000),
	}
	if err := s.handleReceipt(receipt); err == nil {
		t.Fatal("setup: the receipt write did not fail")
	}
	if !s.HandleEvent(receipt) {
		t.Fatal("receipt not acknowledged; whatsmeow already acked it")
	}
	time.Sleep(30 * time.Millisecond)
	if n := dialer.n.Load(); n != 0 {
		t.Fatalf("a failed receipt write redialed %d times", n)
	}
}

// An event that can never be stored is still acknowledged, so it is not
// resent forever.
func TestBadEventIsAcked(t *testing.T) {
	st := testStore(t)
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	dialer := &redialCounter{}
	s.SetDialer(dialer)
	s.redialAfter = time.Millisecond
	if !s.HandleEvent(appEvent("222", "222", false, "Ana", reactionApp("", "👍"), "r1", 2000)) {
		t.Fatal("reaction without a target was not acknowledged")
	}
	time.Sleep(20 * time.Millisecond)
	if dialer.n.Load() != 0 {
		t.Fatal("a bad event redialed")
	}
}

// A message that keeps failing while others are stored does not redial every
// few seconds: a stored message no longer resets the redial gap.
func TestRedialGapSurvivesStoredMessages(t *testing.T) {
	st, raw := openWithRaw(t)
	if _, err := raw.Exec(`CREATE TRIGGER broken BEFORE INSERT ON messages WHEN NEW.id = 'bad' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	dialer := &redialCounter{}
	s.SetDialer(dialer)
	s.persistBackoff = []time.Duration{time.Millisecond}
	s.redialAfter = 10 * time.Millisecond
	if s.HandleEvent(textEvent("222", "222", false, "Ana", "x", "bad")) {
		t.Fatal("bad acknowledged")
	}
	waitRedials(t, dialer, 1)
	for i := range 3 {
		if !s.HandleEvent(textEvent("222", "222", false, "Ana", "ok", fmt.Sprintf("ok%d", i))) {
			t.Fatal("good message not stored")
		}
	}
	if s.HandleEvent(textEvent("222", "222", false, "Ana", "x", "bad")) {
		t.Fatal("bad acknowledged")
	}
	time.Sleep(150 * time.Millisecond)
	if n := dialer.n.Load(); n != 1 {
		t.Fatalf("redialed %d times; the gap was reset by stored messages", n)
	}
	// The gap resets only after a real quiet period. At the 30-minute gap a
	// message that fails on every resend fails again just over 30 minutes
	// after the previous failure; that must keep the long gap. The last
	// redial is recent, so a reset (gap 0) would redial at once and a kept
	// gap would wait ~30 minutes.
	setGap := func(sinceFailure time.Duration) {
		s.redialMu.Lock()
		defer s.redialMu.Unlock()
		if s.redialTimer != nil {
			s.redialTimer.Stop()
			s.redialTimer = nil
		}
		now := time.Now()
		s.redialGap = maxRedialGap
		s.lastRedial = now.Add(-time.Second)
		s.lastFailure = now.Add(-sinceFailure)
	}
	setGap(maxRedialGap + time.Second)
	if s.HandleEvent(textEvent("222", "222", false, "Ana", "x", "bad")) {
		t.Fatal("bad acknowledged")
	}
	time.Sleep(150 * time.Millisecond)
	if n := dialer.n.Load(); n != 1 {
		t.Fatalf("redialed %d times; a failure just over maxRedialGap later reset the gap", n)
	}
	// After a quiet period of redialQuietReset the gap starts over.
	setGap(redialQuietReset + time.Second)
	if s.HandleEvent(textEvent("222", "222", false, "Ana", "x", "bad")) {
		t.Fatal("bad acknowledged")
	}
	waitRedials(t, dialer, 2)
}

// WaitEvents lets a handler that is still writing finish before shutdown
// ends the syncer's context.
func TestWaitEventsWaitsForRunningHandler(t *testing.T) {
	st, raw := openWithRaw(t)
	if _, err := raw.Exec(`CREATE TRIGGER busy BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'database is locked'); END`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.persistBackoff = []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}
	acked := make(chan bool, 1)
	go func() { acked <- s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", "t1")) }()
	for s.eventsActive.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _ = raw.Exec(`DROP TRIGGER busy`)
	}()
	if !s.WaitEvents(5 * time.Second) {
		t.Fatal("WaitEvents timed out")
	}
	cancel()
	if !<-acked {
		t.Fatal("the running handler did not finish its write")
	}
}

func waitRedials(t *testing.T, d *redialCounter, n int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for d.n.Load() < n && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if d.n.Load() < n {
		t.Fatalf("redials %d, want %d", d.n.Load(), n)
	}
}

// A retry of an encrypted album fetches only the files not saved yet. With a
// per-attempt timeout, refetching the saved ones every time could keep the
// last file from ever being reached.
func TestEncryptedAlbumRetrySkipsSavedFiles(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.retryBase = 10 * time.Millisecond
	var mu sync.Mutex
	fetched := map[string]int{}
	var failSecond atomic.Bool
	failSecond.Store(true)
	s.SetMedia(mediaFunc(func(ctx context.Context, evt *events.FBMessage) ([]*Media, error) {
		return DecodeMediaForTest(ctx, evt, func(_ context.Context, path string) ([]byte, error) {
			mu.Lock()
			fetched[path]++
			mu.Unlock()
			if path == "p1" && failSecond.Load() {
				return nil, context.DeadlineExceeded
			}
			return []byte("jpeg-" + path), nil
		})
	}), t.TempDir())
	evt := galleryEvent(t, "alb", jpegTransport("p0", 9), jpegTransport("p1", 9))
	if !s.HandleEvent(evt) {
		t.Fatal("album not stored")
	}
	waitDownload(t, st, "fb:live:222", "alb", func(d store.MediaDownload) bool { return d.Attempts == 1 })
	failSecond.Store(false)
	s.StartMediaRetry()
	d := waitDownload(t, st, "fb:live:222", "alb", func(d store.MediaDownload) bool { return d.State == store.DownloadDone })
	if d.Attempts != 2 {
		t.Fatalf("attempts %d, want 2", d.Attempts)
	}
	mu.Lock()
	defer mu.Unlock()
	if fetched["p0"] != 1 || fetched["p1"] != 2 {
		t.Fatalf("fetches %v: the saved file was fetched again", fetched)
	}
	if files := waitFiles(t, st, "fb:live:222", "alb", 2); len(files) != 2 {
		t.Fatalf("files %+v", files)
	}
}

// The saved set also keeps an old error for a saved file out of the outcome:
// an album whose only missing file is fetched finishes, and one whose files
// are all saved finishes without fetching.
func TestDownloadMessageMediaSkipsSavedOrdinals(t *testing.T) {
	evt := galleryEvent(t, "alb", jpegTransport("p0", 9), jpegTransport("p1", 9))
	var calls []string
	fetch := func(_ context.Context, path string) ([]byte, error) {
		calls = append(calls, path)
		return []byte("x"), nil
	}
	files, err := DecodeMediaForTest(withSavedOrdinals(context.Background(), map[int]bool{0: true}), evt, fetch)
	if err != nil || len(files) != 1 || files[0].Ordinal != 1 || len(calls) != 1 || calls[0] != "p1" {
		t.Fatalf("files=%+v err=%v calls=%v", files, err, calls)
	}
	calls = nil
	files, err = DecodeMediaForTest(withSavedOrdinals(context.Background(), map[int]bool{0: true, 1: true}), evt, fetch)
	if !errors.Is(err, errNothingToFetch) || len(files) != 0 || len(calls) != 0 {
		t.Fatalf("all saved: files=%+v err=%v calls=%v", files, err, calls)
	}
}

// A ciphertext hash mismatch is retried (whatsmeow treats it as a bad copy on
// one host); HMAC and plaintext hash mismatches stay final.
func TestCiphertextHashMismatchIsRetried(t *testing.T) {
	enc := fmt.Errorf("part 0: download media: %w", whatsmeow.ErrInvalidMediaEncSHA256)
	if got := mediaFinalState(joinParts(enc)); got != "" {
		t.Fatalf("enc sha256: %q, want a retry", got)
	}
	for _, err := range []error{whatsmeow.ErrInvalidMediaHMAC, whatsmeow.ErrInvalidMediaSHA256} {
		if got := mediaFinalState(joinParts(fmt.Errorf("part 0: %w", err))); got != store.DownloadFailed {
			t.Fatalf("%v: %q, want failed", err, got)
		}
	}
}

// OpenE2EE hands whatsmeow the URL-redacting logger. Removing that wiring
// would put signed media URLs back into the logs.
func TestOpenE2EEWrapsWhatsmeowLogger(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "e2ee.db")
	container, err := openDeviceDB(ctx, dbPath, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	device := container.NewDevice()
	jid := waTypes.JID{User: "111", Device: 7, Server: waTypes.MessengerServer}
	device.ID = &jid
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err = device.Save(ctx); err != nil {
		t.Fatal(err)
	}
	_ = container.Close()
	session := &Session{Platform: "messenger", UserID: 111, WADeviceID: 7, Cookies: map[string]string{"c_user": "111", "xs": "x", "datr": "d"}}
	c, err := session.metaCookies()
	if err != nil {
		t.Fatal(err)
	}
	lc := &Client{Client: messagix.NewClient(c, zerolog.Nop(), &messagix.Config{})}
	e, err := OpenE2EE(ctx, lc, session, "", dbPath, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, ok := e.Client.Log.(redactURLLogger); !ok {
		t.Fatalf("whatsmeow logger is %T, want redactURLLogger", e.Client.Log)
	}
}
