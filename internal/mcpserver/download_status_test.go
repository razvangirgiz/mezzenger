package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestGetAttachmentExplainsMissingFile(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const chat = "fb:archive:56"
	if err := f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "individual"}); err != nil {
		t.Fatal(err)
	}
	ids := []string{"1761000000000-ana", "7523415627042863810", "7523415627051247113", "7523415627059646270", "7523415627059646999"}
	var msgs []store.Message
	for i, id := range ids {
		msgs = append(msgs, store.Message{ChatID: chat, ID: id, SenderID: "ana", TS: int64(1000 + i), Kind: "media"})
	}
	if err := f.store.UpsertMessages(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	next := time.Now().Add(time.Minute).UnixMilli()
	for _, id := range ids[1:4] {
		if _, err := f.store.QueueDownload(ctx, chat, id, "e2ee", []byte("p"), 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.FailDownload(ctx, chat, ids[2], 1, store.DownloadPending, "socket is not connected", next); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.FailDownload(ctx, chat, ids[3], 1, store.DownloadExpired, "media link expired: status code 404", 0); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		ids[0]: "from the Facebook export, which has no media files",
		ids[1]: "download pending",
		ids[2]: "download pending, will retry (attempt 1 failed: socket is not connected)",
		ids[3]: "download failed: media link expired: status code 404",
		ids[4]: "no download was recorded for this live message",
	}
	for id, text := range want {
		res := call(t, f.session, "get_attachment", map[string]any{"chat_id": chat, "message_id": id})
		if got := resultText(t, res); !res.IsError || !strings.Contains(got, text) {
			t.Fatalf("%s: %q, want %q", id, got, text)
		}
	}
	res := call(t, f.session, "get_message", map[string]any{"chat_id": chat, "message_id": ids[3]})
	if got := resultText(t, res); !strings.Contains(got, "download failed: media link expired") {
		t.Fatalf("get_message: %s", got)
	}
	if note := noFileNote(ids[1]); strings.Contains(note, "archive") {
		t.Fatalf("live message in an archive chat called export media: %q", note)
	}
}

// An album with one image saved and another still pending, then failed,
// returns the saved image and says what happened to the rest.
func TestPartialAlbumReportsDownloadStatus(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const chat = "fb:live:222"
	if err := f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "individual"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{{ChatID: chat, ID: "mid.album", SenderID: "ana", TS: 1000, Kind: "media"}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(path, []byte("\x89PNG"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAttachment(ctx, store.Attachment{ChatID: chat, MessageID: "mid.album", Path: path, Mime: "image/png", Kind: "image", Size: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.QueueDownload(ctx, chat, "mid.album", "inbox", []byte(`{"files":[{"ordinal":1,"url":"https://cdn.example/b?oh=tok"}]}`), 0); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		res := call(t, f.session, "get_attachment", map[string]any{"chat_id": chat, "message_id": "mid.album"})
		text := resultText(t, res)
		if res.IsError || !strings.Contains(text, "path: "+path) || !strings.Contains(text, "download incomplete: 1 file saved, others missing: "+want) {
			t.Fatalf("get_attachment: %q, want %q", text, want)
		}
		if got, _ := structured(t, res)["download_status"].(string); !strings.Contains(got, want) {
			t.Fatalf("get_attachment download_status %q, want %q", got, want)
		}
		res = call(t, f.session, "get_message", map[string]any{"chat_id": chat, "message_id": "mid.album"})
		text = resultText(t, res)
		if !strings.Contains(text, "path: "+path) || !strings.Contains(text, "media download incomplete: 1 file saved, others missing: "+want) {
			t.Fatalf("get_message: %q, want %q", text, want)
		}
		if got, _ := structured(t, res)["download_status"].(string); !strings.Contains(got, want) {
			t.Fatalf("get_message download_status %q, want %q", got, want)
		}
		if strings.Contains(text, "tok") {
			t.Fatalf("status leaks the URL: %q", text)
		}
	}
	check("download pending")
	if _, err := f.store.FailDownload(ctx, chat, "mid.album", 1, store.DownloadExpired, "media link expired: part 1: GET https://cdn.example/b?oh=tok returned 403", 0); err != nil {
		t.Fatal(err)
	}
	check("download failed: media link expired: part 1: GET <url> returned 403")

	// Once the download is done, no status is added.
	if _, err := f.store.FinishDownload(ctx, chat, "mid.album", 1); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "get_attachment", map[string]any{"chat_id": chat, "message_id": "mid.album"})
	if text := resultText(t, res); strings.Contains(text, "incomplete") {
		t.Fatalf("done download still reported: %q", text)
	}
}
