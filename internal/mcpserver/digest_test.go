package mcpserver

import (
	"strings"
	"testing"
)

func TestUnreadDigest(t *testing.T) {
	f := newFixture(t)
	f.seed(t)

	res := call(t, f.session, "unread_digest", map[string]any{})
	if res.IsError {
		t.Fatalf("digest: %s", resultText(t, res))
	}
	text := resultText(t, res)
	for _, want := range []string{"3 chats", "2 unread", "4 messages waiting", "unread=2", "unread=0", "Mulțumesc!", "mesaj citit"} {
		if !strings.Contains(text, want) {
			t.Fatalf("digest text missing %q:\n%s", want, text)
		}
	}
	out := structured(t, res)
	if number(t, out, "chats") != 3 || number(t, out, "unread_chats") != 2 || number(t, out, "unread_messages") != 4 {
		t.Fatalf("totals: %#v", out)
	}
	if out["more"] != false {
		t.Fatalf("more: %#v", out["more"])
	}
	items := items(t, out, "items")
	if len(items) != 3 {
		t.Fatalf("items: %#v", items)
	}
	ids := make([]string, len(items))
	unread := make([]float64, len(items))
	for i, raw := range items {
		item := raw.(map[string]any)
		ids[i] = item["chat_id"].(string)
		unread[i] = item["unread"].(float64)
	}
	if ids[0] != "ana" || ids[1] != "200" || ids[2] != "300" {
		t.Fatalf("order: %v", ids)
	}
	if unread[0] != 2 || unread[1] != 2 || unread[2] != 0 {
		t.Fatalf("unread: %v", unread)
	}
	preview := items[0].(map[string]any)["preview"].(map[string]any)
	if preview["text"] != "Mulțumesc!" || preview["intent"] != "other" {
		t.Fatalf("preview: %#v", preview)
	}

	res = call(t, f.session, "unread_digest", map[string]any{"limit": 1})
	out = structured(t, res)
	if out["more"] != true || len(itemsOf(t, out)) != 1 || itemsOf(t, out)[0].(map[string]any)["chat_id"] != "ana" {
		t.Fatalf("page: %#v", out)
	}
	if !strings.Contains(resultText(t, res), "Showing 1 of 3") {
		t.Fatalf("truncated text:\n%s", resultText(t, res))
	}
}

func TestUnreadDigestShowsLabelAndAge(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	if _, err := f.store.SetChatLabel(t.Context(), "ana", "adopters"); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "unread_digest", map[string]any{"limit": 1})
	if res.IsError {
		t.Fatalf("digest: %s", resultText(t, res))
	}
	text := resultText(t, res)
	if !strings.Contains(text, "labels=adopters") || (!strings.Contains(text, "ago)") && !strings.Contains(text, "just now)")) {
		t.Fatalf("digest text:\n%s", text)
	}
	item := items(t, structured(t, res), "items")[0].(map[string]any)
	if strings.Join(stringList(t, item["labels"]), ",") != "adopters" {
		t.Fatalf("labels: %#v", item["labels"])
	}
	if item["last_age"] == "" {
		t.Fatalf("age: %#v", item)
	}
}

func itemsOf(t *testing.T, m map[string]any) []any {
	t.Helper()
	return items(t, m, "items")
}
