package live

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"os"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestInboxPhotoIsRetrievable(t *testing.T) {
	page1 := []byte{0xff, 0xd8, 0xff, 0xd9}
	page2 := []byte{0xff, 0xd8, 0xff, 0x01, 0xd9}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Cookie") != "" {
			t.Errorf("media fetch sent cookies")
		}
		if r.Header.Get("User-Agent") == "" {
			t.Errorf("media fetch had no user agent")
		}
		switch r.URL.Path {
		case "/page-1.jpg":
			_, _ = w.Write(page1)
		case "/page-2.jpg":
			_, _ = w.Write(page2)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(nil, t.TempDir())
	syncer.SetFetcher(HTTPFetcher{})
	tbl := &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{
			ThreadKey: 555, ThreadType: table.ONE_TO_ONE,
		}},
		LSInsertMessage: []*table.LSInsertMessage{{
			ThreadKey: 555, MessageId: "mid.passport", SenderId: 555, TimestampMs: 2000, Text: "passport",
		}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{
			{
				ThreadKey: 555, MessageId: "mid.passport", AttachmentFbid: "fbid-1", AttachmentIndex: 0,
				AttachmentType: table.AttachmentTypeImage, PlayableUrl: srv.URL + "/page-1.jpg",
				PlayableUrlMimeType: "image/jpeg", Filename: "passport-1.jpg",
			},
			{
				ThreadKey: 555, MessageId: "mid.passport", AttachmentFbid: "fbid-2", AttachmentIndex: 1,
				AttachmentType: table.AttachmentTypeImage, PlayableUrl: srv.URL + "/page-2.jpg",
				PlayableUrlMimeType: "image/jpeg", Filename: "passport-2.jpg",
			},
		},
	}
	handleInboxEvent(ctx, syncer, tbl)
	files := waitFiles(t, st, "fb:live:555", "mid.passport", 2)
	waitIdle(t, syncer)
	if hits.Load() != 2 || files[0].Ordinal != 0 || files[1].Ordinal != 1 {
		t.Fatalf("hits=%d files=%+v", hits.Load(), files)
	}
	got1, err := os.ReadFile(files[0].Path)
	got2, err2 := os.ReadFile(files[1].Path)
	if err != nil || err2 != nil || string(got1) != string(page1) || string(got2) != string(page2) {
		t.Fatalf("inbox bytes: %q %q %v %v", got1, got2, err, err2)
	}
}

func TestInboxDuplicateFileIDStoresOnce(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte{0xff, 0xd8})
	}))
	t.Cleanup(srv.Close)
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(nil, t.TempDir())
	syncer.SetFetcher(HTTPFetcher{})
	blob := func(index int64) *table.LSInsertBlobAttachment {
		return &table.LSInsertBlobAttachment{
			ThreadKey: 555, MessageId: "mid.dup", AttachmentFbid: "same-fbid", AttachmentIndex: index,
			AttachmentType: table.AttachmentTypeImage, PlayableUrl: srv.URL + "/a.jpg",
			PlayableUrlMimeType: "image/jpeg", Filename: "a.jpg",
		}
	}
	if err := syncer.ApplyTable(ctx, &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{ThreadKey: 555, ThreadType: table.ONE_TO_ONE}},
		LSInsertMessage:      []*table.LSInsertMessage{{ThreadKey: 555, MessageId: "mid.dup", SenderId: 555, TimestampMs: 2000}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{
			blob(0), blob(1),
		},
	}); err != nil {
		t.Fatal(err)
	}
	files := waitFiles(t, st, "fb:live:555", "mid.dup", 1)
	waitIdle(t, syncer)
	if hits.Load() != 1 || len(files) != 1 {
		t.Fatalf("hits=%d files=%+v", hits.Load(), files)
	}
}

func TestInboxSkipsEncryptedThread(t *testing.T) {
	var hits atomic.Int32
	syncer, st := inboxSyncer(t, fetchFunc(func(context.Context, string, int64) ([]byte, error) {
		hits.Add(1)
		return []byte{1}, nil
	}))
	ctx := context.Background()
	if err := syncer.ApplyTable(ctx, &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{
			ThreadKey: 555, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE,
		}},
		LSInsertMessage: []*table.LSInsertMessage{{
			ThreadKey: 555, MessageId: "mid.e2ee", SenderId: 555, TimestampMs: 2000,
		}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{{
			ThreadKey: 555, MessageId: "mid.e2ee", AttachmentFbid: "fbid",
			AttachmentType: table.AttachmentTypeImage, PlayableUrl: "https://example.test/a.jpg",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, syncer)
	if hits.Load() != 0 {
		t.Fatalf("encrypted thread was downloaded %d times", hits.Load())
	}
	if _, err := st.Message(ctx, "fb:live:555", "mid.e2ee"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("encrypted inbox message was stored: %v", err)
	}
}

func TestInboxOrphanBlobIsStored(t *testing.T) {
	body := []byte{0xff, 0xd8, 0xff, 0xd9}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	syncer, st := inboxSyncer(t, HTTPFetcher{})
	ctx := context.Background()
	if err := syncer.ApplyTable(ctx, &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{ThreadKey: 555, ThreadType: table.ONE_TO_ONE}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{{
			ThreadKey: 555, MessageId: "mid.orphan", AttachmentFbid: "fbid",
			AttachmentType: table.AttachmentTypeImage, PlayableUrl: srv.URL + "/a.jpg",
			PlayableUrlMimeType: "image/jpeg", Filename: "orphan.jpg", TimestampMs: 3000,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	waitFiles(t, st, "fb:live:555", "mid.orphan", 1)
	msg, err := st.Message(ctx, "fb:live:555", "mid.orphan")
	if err != nil {
		t.Fatal(err)
	}
	if msg.SenderID != "fbp:555" || msg.Kind != "media" || msg.FromMe {
		t.Fatalf("orphan message: %+v", msg)
	}
}

func TestInboxMediaKeepsExistingSender(t *testing.T) {
	body := []byte{0xff, 0xd8}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	syncer, st := inboxSyncer(t, HTTPFetcher{})
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:diane", Kind: "individual", Name: "Diane", FBThreadKey: 555}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{{
		ChatID: "fb:archive:diane", ID: "mid.keep", SenderID: "fbp:555", TS: 1000, Text: "keep me", Kind: "text",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := syncer.ApplyTable(ctx, &table.LSTable{
		LSInsertMessage: []*table.LSInsertMessage{{
			ThreadKey: 555, MessageId: "mid.keep", SenderId: 999, TimestampMs: 2000, Text: "",
		}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{{
			ThreadKey: 555, MessageId: "mid.keep", AttachmentFbid: "fbid",
			AttachmentType: table.AttachmentTypeFile, PlayableUrl: srv.URL + "/p.pdf",
			PlayableUrlMimeType: "application/pdf", Filename: "passport.pdf",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	waitFiles(t, st, "fb:archive:diane", "mid.keep", 1)
	msg, err := st.Message(ctx, "fb:archive:diane", "mid.keep")
	if err != nil {
		t.Fatal(err)
	}
	if msg.SenderID != "fbp:555" || msg.Text != "keep me" || msg.Kind != "text" {
		t.Fatalf("existing message was rewritten: %+v", msg)
	}
}

func TestInboxSkipsOversizedAndUnsent(t *testing.T) {
	var hits atomic.Int32
	syncer, st := inboxSyncer(t, fetchFunc(func(context.Context, string, int64) ([]byte, error) {
		hits.Add(1)
		return []byte{1, 2, 3}, nil
	}))
	ctx := context.Background()
	if err := syncer.ApplyTable(ctx, &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{ThreadKey: 555, ThreadType: table.ONE_TO_ONE}},
		LSInsertMessage: []*table.LSInsertMessage{
			{ThreadKey: 555, MessageId: "mid.big", SenderId: 555, TimestampMs: 2000},
			{ThreadKey: 555, MessageId: "mid.unsent", SenderId: 555, TimestampMs: 2000, IsUnsent: true},
		},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{
			{
				ThreadKey: 555, MessageId: "mid.big", AttachmentFbid: "big",
				AttachmentType: table.AttachmentTypeImage, PlayableUrl: "https://example.test/big.jpg",
				Filesize: maxMediaBytes + 1,
			},
			{
				ThreadKey: 555, MessageId: "mid.unsent", AttachmentFbid: "gone",
				AttachmentType: table.AttachmentTypeImage, PlayableUrl: "https://example.test/gone.jpg",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, syncer)
	if hits.Load() != 0 {
		t.Fatalf("skipped files were fetched %d times", hits.Load())
	}
	if _, err := st.Attachment(ctx, "fb:live:555", "mid.big"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("oversized file was stored: %v", err)
	}
	if _, err := st.Message(ctx, "fb:live:555", "mid.unsent"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unsent message was stored: %v", err)
	}
}

func TestInboxGroupThread(t *testing.T) {
	body := []byte{0xff, 0xd8}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	syncer, st := inboxSyncer(t, HTTPFetcher{})
	ctx := context.Background()
	if err := syncer.ApplyTable(ctx, &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{ThreadKey: 900, ThreadType: table.GROUP_THREAD}},
		LSInsertMessage: []*table.LSInsertMessage{{
			ThreadKey: 900, MessageId: "mid.group", SenderId: 777, TimestampMs: 2000,
		}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{{
			ThreadKey: 900, MessageId: "mid.group", AttachmentFbid: "fbid",
			AttachmentType: table.AttachmentTypeImage, PlayableUrl: srv.URL + "/g.jpg",
			PlayableUrlMimeType: "image/jpeg",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	waitFiles(t, st, "fb:live:thread:900", "mid.group", 1)
	chat, err := st.Chat(ctx, "fb:live:thread:900")
	if err != nil || chat.Kind != "group" {
		t.Fatalf("group chat: %+v %v", chat, err)
	}
}

func TestInboxSocketErrorDoesNotExpireSession(t *testing.T) {
	st := testStore(t)
	tracker := NewStatusTracker(t.TempDir() + "/live-status.json")
	tracker.Set(StatusConnected, "")
	syncer := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetStatusTracker(tracker)
	handleInboxEvent(context.Background(), syncer, &messagix.PermanentErrorEvent{Err: errors.New("socket closed")})
	snap := tracker.Snapshot()
	if snap.Expired || snap.State != StatusConnected {
		t.Fatalf("inbox error changed session state: %+v", snap)
	}
}

func TestWatchInboxRequiresClient(t *testing.T) {
	var c *Client
	if err := c.WatchInbox(context.Background(), nil); err == nil {
		t.Fatal("nil client was accepted")
	}
	c = &Client{}
	syncer := NewSyncer(context.Background(), testStore(t), 111, "Me", nil, nil, zerolog.Nop())
	if err := c.WatchInbox(context.Background(), syncer); err == nil {
		t.Fatal("unloaded client was accepted")
	}
	if err := (&Client{Client: &messagix.Client{}}).WatchInbox(context.Background(), nil); err == nil {
		t.Fatal("nil syncer was accepted")
	}
}

func inboxSyncer(t *testing.T, fetcher FileFetcher) (*Syncer, *store.Store) {
	t.Helper()
	st := testStore(t)
	syncer := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(nil, t.TempDir())
	syncer.SetFetcher(fetcher)
	return syncer, st
}

type fetchFunc func(context.Context, string, int64) ([]byte, error)

func (f fetchFunc) Fetch(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	return f(ctx, rawURL, limit)
}
