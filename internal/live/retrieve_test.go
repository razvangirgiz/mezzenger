package live_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/mcpserver"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

// TestGetAttachmentReturnsLiveGallery proves an encrypted photo album is
// decoded, stored, and returned by get_attachment, including the image bytes.
func TestGetAttachmentReturnsLiveGallery(t *testing.T) {
	page1 := []byte{0xff, 0xd8, 0xff, 0xd9}
	page2 := []byte{0xff, 0xd8, 0xff, 0x00, 0xd9}
	evt, err := live.GalleryMessageForTest("album-1", []string{"/v/page-1", "/v/page-2"}, []uint64{4, 5})
	if err != nil {
		t.Fatal(err)
	}
	st := openStore(t)
	syncer := live.NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(pathMedia{pages: map[string][]byte{
		"/v/page-1": page1,
		"/v/page-2": page2,
	}}, t.TempDir())
	syncer.HandleEvent(evt)

	session := toolSession(t, st)
	// Pages are stored as they download: wait for both, not just the first.
	res := waitAttachment(t, session, "fb:live:222", "album-1")
	for deadline := time.Now().Add(2 * time.Second); len(res.Content) < 3 && time.Now().Before(deadline); {
		time.Sleep(15 * time.Millisecond)
		res = waitAttachment(t, session, "fb:live:222", "album-1")
	}
	if len(res.Content) != 3 {
		t.Fatalf("content blocks: %d\n%s", len(res.Content), toolText(t, res))
	}
	first, ok := res.Content[1].(*mcp.ImageContent)
	second, ok2 := res.Content[2].(*mcp.ImageContent)
	if !ok || !ok2 || string(first.Data) != string(page1) || string(second.Data) != string(page2) || first.MIMEType != "image/jpeg" {
		t.Fatalf("live gallery bytes: %#v %#v", res.Content[1], res.Content[2])
	}
	out := toolObject(t, res)
	if out["inline"] != true || out["mime"] != "image/jpeg" {
		t.Fatalf("live gallery output: %#v", out)
	}
}

// TestGetAttachmentReturnsInboxPhoto proves a Messenger inbox photo is
// downloaded and returned by the same tool.
func TestGetAttachmentReturnsInboxPhoto(t *testing.T) {
	page := []byte{0xff, 0xd8, 0xff, 0xd9}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(page)
	}))
	t.Cleanup(srv.Close)

	st := openStore(t)
	syncer := live.NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(nil, t.TempDir())
	syncer.SetFetcher(live.HTTPFetcher{})
	if err := syncer.ApplyTable(context.Background(), &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{
			ThreadKey: 555, ThreadType: table.ONE_TO_ONE,
		}},
		LSInsertMessage: []*table.LSInsertMessage{{
			ThreadKey: 555, MessageId: "mid.passport", SenderId: 555, TimestampMs: 2000, Text: "passport",
		}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{{
			ThreadKey: 555, MessageId: "mid.passport", AttachmentFbid: "fbid-1",
			AttachmentType: table.AttachmentTypeImage, PlayableUrl: srv.URL + "/passport.jpg",
			PlayableUrlMimeType: "image/jpeg", Filename: "passport.jpg",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	session := toolSession(t, st)
	res := waitAttachment(t, session, "fb:live:555", "mid.passport")
	if len(res.Content) != 2 {
		t.Fatalf("content blocks: %d\n%s", len(res.Content), toolText(t, res))
	}
	image, ok := res.Content[1].(*mcp.ImageContent)
	if !ok || string(image.Data) != string(page) || image.MIMEType != "image/jpeg" {
		t.Fatalf("inbox photo: %#v", res.Content[1])
	}
}

type pathMedia struct {
	pages map[string][]byte
}

func (p pathMedia) DownloadMedia(ctx context.Context, evt *events.FBMessage) ([]*live.Media, error) {
	return live.DecodeMediaForTest(ctx, evt, func(_ context.Context, path string) ([]byte, error) {
		data, ok := p.pages[path]
		if !ok {
			return nil, errMissing(path)
		}
		return data, nil
	})
}

type missingPath string

func (m missingPath) Error() string { return "unexpected path " + string(m) }

func errMissing(path string) error { return missingPath(path) }

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func toolSession(t *testing.T, st *store.Store) *mcp.ClientSession {
	t.Helper()
	srv := mcpserver.New(st, mcpserver.Options{Version: "test", Location: time.UTC})
	left, right := mcp.NewInMemoryTransports()
	ctx := context.Background()
	serverSession, err := srv.Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func waitAttachment(t *testing.T, session *mcp.ClientSession, chatID, messageID string) *mcp.CallToolResult {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "get_attachment",
			Arguments: map[string]any{"chat_id": chatID, "message_id": messageID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			return res
		}
		last = toolText(t, res)
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("get_attachment did not return the file: %s", last)
	return nil
}

func toolText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		return ""
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return ""
	}
	return text.Text
}

func toolObject(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured content is %T", res.StructuredContent)
	}
	return m
}
