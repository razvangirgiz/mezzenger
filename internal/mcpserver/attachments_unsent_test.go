package mcpserver

import (
	"context"
	"github.com/razvangirgiz/mezzenger/internal/store"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRevokedMediaCannotBeReadByReference(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "private-media.txt")
	for _, err := range []error{
		os.WriteFile(path, []byte("withdrawn content"), 0600),
		f.store.UpsertChat(ctx, store.Chat{ID: "blocked", Kind: "individual"}),
		f.store.UpsertMessages(ctx, []store.Message{{ChatID: "blocked", ID: "removed", Kind: "media", TS: 1000}}),
		f.store.UpsertAttachment(ctx, store.Attachment{ChatID: "blocked", MessageID: "removed", Path: path, Mime: "text/plain", Kind: "file", Size: 17}),
		f.store.UnsendMessage(ctx, "blocked", "removed", 2000),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"get_attachment", "get_media", "get_message"} {
		res := call(t, f.session, tool, map[string]any{"chat_id": "blocked", "message_id": "removed"})
		text := resultText(t, res)
		if strings.Contains(text, path) || strings.Contains(text, "withdrawn content") || tool != "get_message" && !res.IsError {
			t.Errorf("%s exposes revoked attachment", tool)
		}
	}
}
