package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestAttachmentAlbumInlineBudget(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	if err := f.store.UpsertMessages(ctx, []store.Message{{ChatID: "ana", ID: "budget", TS: testBase, Kind: "media"}}); err != nil {
		t.Fatal(err)
	}
	for i, size := range []int{3 << 20, 3 << 20, 2 << 20} {
		path := filepath.Join(t.TempDir(), "image.jpg")
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpsertAttachment(ctx, store.Attachment{ChatID: "ana", MessageID: "budget", Ordinal: i, Path: path, Mime: "image/jpeg", Kind: "image", Size: int64(size)}); err != nil {
			t.Fatal(err)
		}
	}
	res := call(t, f.session, "get_attachment", map[string]any{"chat_id": "ana", "message_id": "budget"})
	if res.IsError || !strings.Contains(resultText(t, res), "album inline budget exceeded") {
		t.Fatalf("result: %s", resultText(t, res))
	}
	var total int
	for _, content := range res.Content {
		if img, ok := content.(*mcp.ImageContent); ok {
			total += len(img.Data)
		}
	}
	if total != maxInlineAttachment {
		t.Fatalf("inline bytes = %d", total)
	}
	files := structured(t, res)["attachments"].([]any)
	for i, want := range []bool{true, false, true} {
		if files[i].(map[string]any)["inline"] != want {
			t.Fatalf("file %d: %+v", i, files[i])
		}
	}
}

func TestAppendInlineFileSizeAndErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "image.jpg")
	if err := os.WriteFile(path, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		path            string
		budget          int64
		inline, missing bool
	}{
		{"fits", path, 5, true, false},
		{"budget", path, 4, false, false},
		{"empty budget", path, 0, false, false},
		{"missing", path + ".missing", 5, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := textResult("")
			inline, _, missing, err := appendInlineFile(res, store.Attachment{Path: tc.path, Mime: "image/jpeg", Size: 1}, tc.budget)
			if inline != tc.inline || missing != tc.missing || (err != nil) != tc.missing {
				t.Fatalf("inline=%v missing=%v err=%v", inline, missing, err)
			}
		})
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxInlineAttachment + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	res := textResult("")
	inline, _, missing, err := appendInlineFile(res, store.Attachment{Path: path, Mime: "image/jpeg", Size: 1}, maxInlineAttachment)
	if inline || missing || err != nil || len(res.Content) != 1 {
		t.Fatalf("oversized actual file: inline=%v missing=%v err=%v", inline, missing, err)
	}
}
