package mcpserver

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestCatchUpWindowsAndArchiveFreshness(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	twoHoursAgo := now.Add(-2 * time.Hour)
	old := now.AddDate(0, -4, 0)
	newest := now.Add(-15 * time.Minute)
	for _, chat := range []store.Chat{
		{ID: "recent", Name: "Recent chat", Kind: "group", LastRead: old.Add(-time.Minute).UnixMilli()},
		{ID: "yesterday", Name: "Midrange chat", Kind: "individual"},
		{ID: "older", Name: "Older chat", Kind: "individual", LastActivity: now.UnixMilli()},
		{ID: "answered", Name: "Answered chat", Kind: "individual"},
	} {
		if err := f.store.UpsertChat(ctx, chat); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "recent", ID: "read", TS: old.Add(-time.Minute).UnixMilli(), Text: "already read", Kind: "text"},
		{ChatID: "recent", ID: "old", TS: old.UnixMilli(), Text: "old in recent chat", Kind: "text"},
		{ChatID: "recent", ID: "boundary", TS: twoHoursAgo.UnixMilli(), Text: "on the boundary", Kind: "text"},
		{ChatID: "recent", ID: "latest", TS: now.Add(-30 * time.Minute).UnixMilli(), Text: "just received", Kind: "text"},
		{ChatID: "recent", ID: "event", TS: now.Add(-20 * time.Minute).UnixMilli(), Text: "group event", Kind: "system"},
		{ChatID: "yesterday", ID: "mid", TS: now.Add(-5 * time.Hour).UnixMilli(), Text: "earlier today", Kind: "text"},
		{ChatID: "older", ID: "old1", TS: old.UnixMilli(), Text: "not in the older summary", Kind: "text"},
		{ChatID: "older", ID: "old2", TS: old.Add(time.Minute).UnixMilli(), Text: "older summary", Kind: "text"},
		{ChatID: "answered", ID: "a", TS: newest.UnixMilli(), Text: "answered incoming", Kind: "text"},
		{ChatID: "answered", ID: "b", TS: newest.UnixMilli(), Text: "my response", Kind: "text", FromMe: true},
		{ChatID: "answered", ID: "event", TS: newest.UnixMilli(), Text: "system event after my response", Kind: "system"},
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name                        string
		args                        map[string]any
		recentChats, recentMessages float64
	}{
		{"default", map[string]any{}, 2, 3},
		{"relative", map[string]any{"hours": 1}, 1, 1},
		{"absolute", map[string]any{"since": twoHoursAgo.Format(time.RFC3339)}, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ageBefore := messageAge(time.Now(), newest.UnixMilli())
			res := call(t, f.session, "catch_up", tc.args)
			ageAfter := messageAge(time.Now(), newest.UnixMilli())
			text := resultText(t, res)
			if res.IsError {
				t.Fatal(text)
			}
			out := structured(t, res)
			if number(t, out, "unread_chats") != 3 || number(t, out, "unread_messages") != 6 ||
				number(t, out, "recent_chats") != tc.recentChats || number(t, out, "recent_messages") != tc.recentMessages {
				t.Fatalf("wrong counts: %v", out)
			}
			older := strings.Index(text, "Older unread (before")
			if older < 0 || !strings.Contains(text[:older], "Recent chat") || !strings.Contains(text[older:], "Older chat") {
				t.Fatalf("missing window separation: %s", text)
			}
			for _, unwanted := range []string{"Answered chat", "my response", "group event", "already read",
				"old in recent chat", "not in the older summary", "local archive only", "Messenger live not configured"} {
				if strings.Contains(text, unwanted) {
					t.Fatalf("unexpected %q in %s", unwanted, text)
				}
			}
			if got := strings.Contains(text, "on the boundary"); got != (tc.name != "relative") {
				t.Fatalf("wrong preview cutoff: %s", text)
			}
			source := out["source"].(map[string]any)
			age := source["newest_age"]
			if source["live_state"] != "not configured" || source["newest_message"] != newest.Format(time.RFC3339) ||
				(age != ageBefore && age != ageAfter) ||
				!strings.Contains(text, fmt.Sprintf("Newest stored message: %s (%s).", newest.Format(time.RFC3339), age)) {
				t.Fatalf("freshness did not reflect the DB with no live session: %v\n%s", source, text)
			}
		})
	}
}

func TestCatchUpRejectsInvalidWindow(t *testing.T) {
	f := newFixture(t)
	for _, args := range []map[string]any{
		{"since": "yesterday"}, {"since": "2026-10-20", "hours": 1}, {"hours": 0}, {"hours": -1},
	} {
		if res := call(t, f.session, "catch_up", args); !res.IsError {
			t.Errorf("accepted invalid window %v", args)
		}
	}
}

func TestCatchUpAfterUnsend(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const chat = "unsend"
	if err := f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "individual"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: chat, ID: "received", TS: testBase, Text: "still waiting", Kind: "text"},
		{ChatID: chat, ID: "sent", TS: testBase + testMin, Text: "my reply", Kind: "text", FromMe: true},
	}); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"since": "2026-10-20"}
	checkCount := func(want float64) {
		t.Helper()
		res := call(t, f.session, "catch_up", args)
		if res.IsError {
			t.Fatal(resultText(t, res))
		}
		out := structured(t, res)
		if number(t, out, "unread_chats") != want || number(t, out, "unread_messages") != want {
			t.Fatalf("want %v unread chat/messages: %v", want, out)
		}
	}
	checkCount(0)
	if err := f.store.UnsendMessage(ctx, chat, "sent", testBase+2*testMin); err != nil {
		t.Fatal(err)
	}
	checkCount(1)
}

func TestCatchUpAtMaximumLimit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var messages []store.Message
	for i := 0; i < 51; i++ {
		id := fmt.Sprintf("chat-%02d", i)
		if err := f.store.UpsertChat(ctx, store.Chat{ID: id, Kind: "individual"}); err != nil {
			t.Fatal(err)
		}
		messages = append(messages, store.Message{ChatID: id, ID: "received", TS: testBase, Text: "still waiting", Kind: "text"})
	}
	if err := f.store.UpsertMessages(ctx, messages); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "catch_up", map[string]any{"limit": 50})
	out := structured(t, res)
	if number(t, out, "unread_chats") != 51 || len(items(t, out, "chats")) != 50 || out["more"] != true {
		t.Fatal("expected a capped page with more unread chats")
	}
	text := resultText(t, res)
	if !strings.Contains(text, "list_chats filter=unread") || !strings.Contains(text, "includes chats you last replied to") || strings.Contains(text, "Raise limit") {
		_, hint, _ := strings.Cut(text, "Showing ")
		t.Fatalf("wrong paging guidance at the limit: %s", hint)
	}
}

func TestCatchUpCompactMediaAndBoundedPreview(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const id = "chat"
	if err := f.store.UpsertChat(ctx, store.Chat{ID: id, Kind: "individual"}); err != nil {
		t.Fatal(err)
	}
	msgs := make([]store.Message, 0, 11)
	for i := 0; i < 11; i++ {
		m := store.Message{ChatID: id, ID: fmt.Sprintf("m%02d", i), SenderID: "ana", TS: testBase + int64(i)*testMin, Text: "earlier line", Kind: "text"}
		switch i {
		case 8:
			m.Kind, m.Text = "photo", ""
		case 9:
			m.Kind, m.Text = "media", "mixed album"
		case 10:
			m.Kind, m.Text = "media", "latest album"
		}
		msgs = append(msgs, m)
	}
	if err := f.store.UpsertMessages(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	addFiles := func(messageID string, kinds ...string) {
		t.Helper()
		for i, kind := range kinds {
			a := store.Attachment{ChatID: id, MessageID: messageID, Ordinal: i,
				Path: filepath.Join(dir, fmt.Sprintf("raw-file-%d", i)), Filename: fmt.Sprintf("raw-file-%d", i),
				Mime: "image/jpeg", Kind: kind, Width: 1277, Height: 1210, Size: 305869}
			if kind == "video" {
				a.Mime = "video/mp4"
			}
			if err := f.store.UpsertAttachment(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
	}
	addFiles("m09", "image", "image", "video")
	addFiles("m10", "image", "image", "image", "image", "image")
	if _, err := f.store.QueueDownload(ctx, id, "m09", "e2ee", []byte("{}"), 0); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.store.FailDownload(ctx, id, "m09", 1, store.DownloadFailed, "part 3 is larger than 26214400 bytes", 0); err != nil || !ok {
		t.Fatalf("recording oversized album part: %v, %v", ok, err)
	}

	res := call(t, f.session, "catch_up", map[string]any{"since": "2026-10-20"})
	text := resultText(t, res)
	for _, want := range []string{"11 messages waiting", "8 earlier messages in this window", "ana: [image]  (id m08)", "[2 images, 1 video; download incomplete] mixed album", "[5 images] latest album"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	for _, unwanted := range []string{"raw-file", "image/jpeg", "1277x1210", "earlier line"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("unexpected %q in %s", unwanted, text)
		}
	}
	chat := items(t, structured(t, res), "chats")[0].(map[string]any)
	preview := items(t, chat, "preview")
	if len(preview) != 3 {
		t.Fatalf("unbounded preview: %v", preview)
	}
	for i, want := range []string{"m08", "m09", "m10"} {
		if msg := preview[i].(map[string]any); msg["id"] != want || msg["attachments"] != nil {
			t.Errorf("unexpected compact preview: %v", msg)
		}
	}
	if latest := chat["latest"].(map[string]any); latest["id"] != "m10" || latest["media_summary"] != "[5 images]" {
		t.Fatalf("unexpected latest preview: %v", latest)
	}
}
