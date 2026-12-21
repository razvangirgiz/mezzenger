package live

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func photoEvent(id string) *events.FBMessage {
	app := contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ImageMessage{
			ImageMessage: &waConsumerApplication.ConsumerApplication_ImageMessage{},
		},
	})
	return appEvent("222", "222", false, "Ana", app, id, 1000)
}

func waitDownload(t *testing.T, st *store.Store, chatID, messageID string, ok func(store.MediaDownload) bool) store.MediaDownload {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var d store.MediaDownload
	var err error
	for time.Now().Before(deadline) {
		if d, err = st.Download(context.Background(), chatID, messageID); err == nil && ok(d) {
			return d
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("download %s/%s: %+v %v", chatID, messageID, d, err)
	return d
}

// A photo queued by a process that stops before downloading it is fetched by
// the next process from the stored payload alone.
func TestPendingDownloadSurvivesRestart(t *testing.T) {
	st := testStore(t)
	first, stop := context.WithCancel(context.Background())
	a := NewSyncer(first, st, 111, "Me", nil, nil, zerolog.Nop())
	a.SetMedia(mediaFunc(func(ctx context.Context, _ *events.FBMessage) ([]*Media, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}), t.TempDir())
	a.HandleEvent(photoEvent("p1"))
	d, err := st.Download(context.Background(), "fb:live:222", "p1")
	if err != nil || d.State != store.DownloadPending || d.Source != sourceE2EE || len(d.Payload) == 0 {
		t.Fatalf("not persisted before ack: %+v %v", d, err)
	}
	stop()
	waitIdle(t, a)
	if d, _ = st.Download(context.Background(), "fb:live:222", "p1"); d.State != store.DownloadPending || d.Attempts != 0 {
		t.Fatalf("shutdown counted as a failed attempt: %+v", d)
	}

	// The first attempt's lease is still running; it is not resumed before it
	// ends. Simulate the lease running out.
	if err = st.LeaseDownload(context.Background(), "fb:live:222", "p1", 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	b.SetMedia(mediaFunc(func(_ context.Context, evt *events.FBMessage) ([]*Media, error) {
		if evt.GetConsumerApplication().GetPayload().GetContent().GetImageMessage() == nil {
			return nil, errors.New("stored message lost the image")
		}
		return []*Media{{Data: []byte("jpeg"), Mime: "image/jpeg", Kind: "image"}}, nil
	}), t.TempDir())
	b.StartMediaRetry()
	waitFiles(t, st, "fb:live:222", "p1", 1)
	d = waitDownload(t, st, "fb:live:222", "p1", func(d store.MediaDownload) bool { return d.State == store.DownloadDone })
	if len(d.Payload) != 0 {
		t.Fatal("payload kept after the file was saved")
	}
}

func TestFailedDownloadRetriesThenGivesUp(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.retryBase, s.retryAttempts = time.Millisecond, 3
	var calls atomic.Int32
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		calls.Add(1)
		return nil, errors.New("connection reset")
	}), t.TempDir())
	s.StartMediaRetry()
	s.HandleEvent(photoEvent("p2"))
	d := waitDownload(t, st, "fb:live:222", "p2", func(d store.MediaDownload) bool { return d.State == store.DownloadFailed })
	if d.Attempts != 3 || !strings.Contains(d.LastError, "gave up after 3 attempts: connection reset") {
		t.Fatalf("gave up: %+v", d)
	}
	waitIdle(t, s)
	if calls.Load() != 3 {
		t.Fatalf("calls %d", calls.Load())
	}
}

func TestRetryRecoversAfterTransientFailure(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.retryBase = time.Millisecond
	var failed atomic.Bool
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		if failed.CompareAndSwap(false, true) {
			return nil, errors.New("socket is not connected")
		}
		return []*Media{{Data: []byte("jpeg"), Mime: "image/jpeg", Kind: "image"}}, nil
	}), t.TempDir())
	s.StartMediaRetry()
	s.HandleEvent(photoEvent("p3"))
	waitFiles(t, st, "fb:live:222", "p3", 1)
	waitDownload(t, st, "fb:live:222", "p3", func(d store.MediaDownload) bool { return d.State == store.DownloadDone })
}

func TestExpiredMediaIsNotRetried(t *testing.T) {
	st := testStore(t)
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		return nil, fmt.Errorf("part 0: download media: %w", whatsmeow.ErrMediaDownloadFailedWith404)
	}), t.TempDir())
	s.HandleEvent(photoEvent("p4"))
	d := waitDownload(t, st, "fb:live:222", "p4", func(d store.MediaDownload) bool { return d.State != store.DownloadPending })
	if d.State != store.DownloadExpired || !strings.HasPrefix(d.LastError, "media link expired:") || d.Attempts != 1 {
		t.Fatalf("expired: %+v", d)
	}
}

func TestInboxDownloadIsPersistedWithoutURLInReason(t *testing.T) {
	syncer, st := inboxSyncer(t, fetchFunc(func(_ context.Context, rawURL string, _ int64) ([]byte, error) {
		return nil, fmt.Errorf("Get %q: media download returned 403 Forbidden", rawURL)
	}))
	if err := st.UpsertChat(context.Background(), store.Chat{ID: "fb:live:222", FBThreadKey: 222, Kind: "individual"}); err != nil {
		t.Fatal(err)
	}
	files := []remoteFile{{url: "https://cdn.example/p.jpg?oh=secret&oe=1", mime: "image/jpeg", kind: "image"}}
	if err := syncer.storeLightspeedMessage(context.Background(), 222, "mid.1", 222, 1000, "", files); err != nil {
		t.Fatal(err)
	}
	d := waitDownload(t, st, "fb:live:222", "mid.1", func(d store.MediaDownload) bool { return d.State != store.DownloadPending })
	if d.State != store.DownloadExpired || strings.Contains(d.LastError, "secret") || !strings.Contains(d.LastError, "<url>") {
		t.Fatalf("inbox expiry: %+v", d)
	}
	job, err := syncer.jobFromRow(store.MediaDownload{Source: sourceInbox, Payload: []byte(`{"files":[{"ordinal":0,"url":"https://x/y"}]}`)})
	if err != nil || job.load == nil || !job.tracked {
		t.Fatalf("inbox job from row: %v", err)
	}
}

func TestJobFromRowRejectsBadPayload(t *testing.T) {
	s := NewSyncer(context.Background(), testStore(t), 111, "Me", nil, nil, zerolog.Nop())
	for _, d := range []store.MediaDownload{
		{Source: sourceE2EE, Payload: []byte("{")},
		{Source: sourceE2EE, Payload: []byte(`{"app":"other"}`)},
		{Source: "ftp", Payload: []byte(`{}`)},
	} {
		if _, err := s.jobFromRow(d); err == nil {
			t.Fatalf("accepted %+v", d)
		}
	}
	raw, err := proto.Marshal(photoEvent("x").GetConsumerApplication())
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(downloadPayload{App: "consumer", Proto: raw})
	if job, err := s.jobFromRow(store.MediaDownload{Source: sourceE2EE, Payload: payload}); err != nil || job.load == nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
}

func TestRetryDelayBacksOff(t *testing.T) {
	s := &Syncer{}
	want := []time.Duration{30 * time.Second, 2 * time.Minute, 8 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		if got := s.retryDelay(i + 1); got != w {
			t.Fatalf("attempt %d: %v, want %v", i+1, got, w)
		}
	}
	if got := safeReason(errors.New("Get \"https://scontent.xx/v/t1?oh=tok\": EOF")); strings.Contains(got, "tok") {
		t.Fatalf("reason keeps url: %s", got)
	}
}

// A row still in backoff is not started at startup: only due rows run.
func TestStartupRespectsBackoff(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payload := storedPhotoPayload(t)
	if _, err := st.QueueDownload(ctx, "c", "later", sourceE2EE, payload, time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.QueueDownload(ctx, "c", "now", sourceE2EE, payload, 0); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		calls.Add(1)
		return []*Media{{Data: []byte("jpeg"), Mime: "image/jpeg", Kind: "image"}}, nil
	}), t.TempDir())
	s.StartMediaRetry()
	waitDownload(t, st, "c", "now", func(d store.MediaDownload) bool { return d.State == store.DownloadDone })
	time.Sleep(50 * time.Millisecond)
	waitIdle(t, s)
	if d, _ := st.Download(ctx, "c", "later"); d.State != store.DownloadPending || calls.Load() != 1 {
		t.Fatalf("backoff ignored at start: %+v calls=%d", d, calls.Load())
	}
}

func storedPhotoPayload(t *testing.T) []byte {
	t.Helper()
	raw, err := proto.Marshal(photoEvent("x").GetConsumerApplication())
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(downloadPayload{App: "consumer", Proto: raw})
	return payload
}

// A media message whose download row cannot be written is not acknowledged,
// so the server redelivers it instead of the file being lost.
func TestUnpersistedDownloadIsNotAcked(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "x.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	raw, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err = raw.Exec(`CREATE TRIGGER no_queue BEFORE INSERT ON media_downloads BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	s.persistBackoff = []time.Duration{time.Millisecond}
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		calls.Add(1)
		return []*Media{{Data: []byte("jpeg"), Mime: "image/jpeg", Kind: "image"}}, nil
	}), t.TempDir())
	if s.HandleEvent(photoEvent("p9")) {
		t.Fatal("event acknowledged although its download was not persisted")
	}
	waitIdle(t, s)
	if calls.Load() != 0 {
		t.Fatalf("download started without a stored row: %d", calls.Load())
	}
	// A plain text message is unaffected.
	if !s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", "t1")) {
		t.Fatal("text message not acknowledged")
	}
	// Once the database accepts the row, the redelivery is stored and acked.
	if _, err = raw.Exec(`DROP TRIGGER no_queue`); err != nil {
		t.Fatal(err)
	}
	if !s.HandleEvent(photoEvent("p9")) {
		t.Fatal("redelivery not acknowledged")
	}
	waitFiles(t, st, "fb:live:222", "p9", 1)
}

// A socket that stays down for a whole attempt does not use up an attempt.
func TestSocketDownIsNotAnAttempt(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		return nil, ErrNotReady
	}), t.TempDir())
	s.HandleEvent(photoEvent("p8"))
	waitIdle(t, s)
	d, err := st.Download(ctx, "fb:live:222", "p8")
	if err != nil || d.State != store.DownloadPending || d.Attempts != 0 || d.NextAttempt <= time.Now().UnixMilli() {
		t.Fatalf("socket down counted: %+v %v", d, err)
	}
}

// The inbox is replayed on every start: a message whose files are saved is
// not downloaded again, and one that gave up is not reset.
func TestInboxReplayDoesNotRequeue(t *testing.T) {
	var calls atomic.Int32
	syncer, st := inboxSyncer(t, fetchFunc(func(context.Context, string, int64) ([]byte, error) {
		calls.Add(1)
		return []byte("jpeg"), nil
	}))
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", FBThreadKey: 222, Kind: "individual"}); err != nil {
		t.Fatal(err)
	}
	files := []remoteFile{{url: "https://cdn.example/a.jpg", mime: "image/jpeg", kind: "image"}}
	if err := syncer.storeLightspeedMessage(ctx, 222, "mid.ok", 222, 1000, "", files); err != nil {
		t.Fatal(err)
	}
	waitDownload(t, st, "fb:live:222", "mid.ok", func(d store.MediaDownload) bool { return d.State == store.DownloadDone })
	waitIdle(t, syncer)

	// Gave up earlier: failed with its attempts used.
	if _, err := st.QueueDownload(ctx, "fb:live:222", "mid.gone", sourceInbox, []byte(`{"files":[{"ordinal":0,"url":"https://old"}]}`), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FailDownload(ctx, "fb:live:222", "mid.gone", 1, store.DownloadFailed, "gave up after 6 attempts", 0); err != nil {
		t.Fatal(err)
	}
	// A message saved before the queue existed has files but no row.
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: "fb:live:222", ID: "mid.old", SenderID: "fb:222", TS: 900, Kind: "media"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAttachment(ctx, store.Attachment{ChatID: "fb:live:222", MessageID: "mid.old", Path: "/x/a.jpg", Mime: "image/jpeg", Kind: "image", Size: 4}); err != nil {
		t.Fatal(err)
	}

	before := calls.Load()
	for _, id := range []string{"mid.ok", "mid.gone", "mid.old"} {
		fresh := []remoteFile{{url: "https://cdn.example/new-" + id, mime: "image/jpeg", kind: "image"}}
		if err := syncer.storeLightspeedMessage(ctx, 222, id, 222, 1000, "", fresh); err != nil {
			t.Fatal(err)
		}
	}
	waitIdle(t, syncer)
	if calls.Load() != before {
		t.Fatalf("replay downloaded again: %d -> %d", before, calls.Load())
	}
	if d, _ := st.Download(ctx, "fb:live:222", "mid.ok"); d.State != store.DownloadDone || len(d.Payload) != 0 {
		t.Fatalf("done row touched: %+v", d)
	}
	d, _ := st.Download(ctx, "fb:live:222", "mid.gone")
	if d.State != store.DownloadFailed || d.Attempts != 1 || !strings.Contains(string(d.Payload), "new-mid.gone") {
		t.Fatalf("failed row: %+v", d)
	}
	if _, err := st.Download(ctx, "fb:live:222", "mid.old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("saved message queued: %v", err)
	}
}

// closeLive waits for running downloads before the lock is released.
func TestWaitMedia(t *testing.T) {
	st := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	release := make(chan struct{})
	s.SetMedia(mediaFunc(func(ctx context.Context, _ *events.FBMessage) ([]*Media, error) {
		<-release
		<-ctx.Done()
		return nil, ctx.Err()
	}), t.TempDir())
	s.HandleEvent(photoEvent("w1"))
	if s.WaitMedia(30 * time.Millisecond) {
		t.Fatal("WaitMedia returned while a download was running")
	}
	close(release)
	cancel()
	if !s.WaitMedia(2 * time.Second) {
		t.Fatal("WaitMedia did not see the download stop")
	}
}

// A message whose chat cannot be created is not acknowledged, so the server
// redelivers it. A failed name write is logged and the message still stored.
func TestUnpersistedChatIsNotAcked(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "x.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	raw, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	s.persistBackoff = []time.Duration{time.Millisecond}

	exec(`CREATE TRIGGER no_chat BEFORE INSERT ON chats BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	if s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", "t1")) {
		t.Fatal("one-to-one message acknowledged although its chat was not created")
	}
	if s.HandleEvent(groupEvent("999", "222", false, "Ana", "salut", "g1")) {
		t.Fatal("group message acknowledged although its chat was not created")
	}
	exec(`DROP TRIGGER no_chat`)

	exec(`CREATE TRIGGER no_name_ins BEFORE INSERT ON contacts BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	exec(`CREATE TRIGGER no_name_upd BEFORE UPDATE ON contacts BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	if !s.HandleEvent(textEvent("222", "222", false, "Ana", "hi", "t1")) {
		t.Fatal("redelivery not acknowledged when only the name write failed")
	}
	if !s.HandleEvent(groupEvent("999", "222", false, "Ana", "salut", "g1")) {
		t.Fatal("group redelivery not acknowledged when only the name write failed")
	}
	exec(`DROP TRIGGER no_name_ins`)
	exec(`DROP TRIGGER no_name_upd`)
	for _, id := range []string{"t1", "g1"} {
		var n int
		if err = raw.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = ?`, id).Scan(&n); err != nil || n != 1 {
			t.Fatalf("message %s stored %d times: %v", id, n, err)
		}
	}

	exec(`CREATE TRIGGER no_touch BEFORE UPDATE OF last_activity ON chats BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	if s.HandleEvent(textEvent("222", "222", false, "Ana", "again", "t2")) {
		t.Fatal("message acknowledged although its chat could not be touched")
	}
}
