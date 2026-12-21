package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestContactTagsTools(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	if err := f.store.UpsertMessages(context.Background(), []store.Message{
		{ChatID: "200", ID: "g3", SenderID: "mihai", TS: testBase + 12*testMin, Text: "looking for a cat", Kind: "text"},
		{ChatID: "200", ID: "g4", SenderID: "ana", TS: testBase + 13*testMin, Text: "the rescue can take the dog", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, f.session, "suggest_contact_tags", map[string]any{})
	if res.IsError {
		t.Fatalf("suggest: %s", resultText(t, res))
	}
	if strings.Contains(resultText(t, res), "personal") {
		t.Fatalf("personal suggested:\n%s", resultText(t, res))
	}
	rescue, ok := findSuggestion(t, res, "ana", "rescue")
	if !ok || !strings.Contains(rescue["reason"].(string), "rescue") {
		t.Fatalf("ana rescue proposal:\n%s", resultText(t, res))
	}
	adopt, ok := findSuggestion(t, res, "ana", "adoptator")
	if !ok {
		t.Fatalf("ana adoptator proposal:\n%s", resultText(t, res))
	}
	mihai, ok := findSuggestion(t, res, "mihai", "adoptator")
	if !ok || !strings.Contains(mihai["reason"].(string), "adoption_request") {
		t.Fatalf("mihai proposal:\n%s", resultText(t, res))
	}
	if _, ok = findSuggestion(t, res, "300", "adoptator"); ok {
		t.Fatal("a bystander was suggested")
	}
	profile := call(t, f.session, "get_contact", map[string]any{"contact_id": "mihai"})
	if strings.Contains(resultText(t, profile), "adoptator") {
		t.Fatal("suggestion became a tag")
	}

	res = call(t, f.session, "accept_tag_suggestion", map[string]any{"ids": []any{suggestionArg(rescue), float64(99999)}})
	if !res.IsError || !strings.Contains(resultText(t, res), "99999") {
		t.Fatalf("bad batch: %s", resultText(t, res))
	}
	res = call(t, f.session, "list_tag_suggestions", map[string]any{"contact_id": "ana", "tag": "rescue"})
	if res.IsError || len(items(t, structured(t, res), "suggestions")) != 1 {
		t.Fatalf("pending after failed accept: %s", resultText(t, res))
	}

	res = call(t, f.session, "set_contact_tag", map[string]any{"contact_id": "ana", "tag": " Rescue "})
	if res.IsError || structured(t, res)["tag"] != "rescue" || !strings.Contains(resultText(t, res), "rescue (manual)") {
		t.Fatalf("manual set: %s", resultText(t, res))
	}
	res = call(t, f.session, "reject_tag_suggestion", map[string]any{"id": suggestionArg(rescue)})
	if res.IsError {
		t.Fatalf("reject manual's proposal: %s", resultText(t, res))
	}
	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "ana"})
	if !strings.Contains(resultText(t, res), "rescue (manual)") {
		t.Fatalf("reject removed a manual tag:\n%s", resultText(t, res))
	}

	res = call(t, f.session, "accept_tag_suggestion", map[string]any{"id": suggestionArg(adopt)})
	if res.IsError || !strings.Contains(resultText(t, res), "accepted") {
		t.Fatalf("accept: %s", resultText(t, res))
	}
	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "ana"})
	text := resultText(t, res)
	if !strings.Contains(text, "adoptator (suggested_accepted)") || !strings.Contains(text, "rescue (manual)") {
		t.Fatalf("sources:\n%s", text)
	}
	if !strings.Contains(text, "Transport") {
		t.Fatalf("chats:\n%s", text)
	}

	res = call(t, f.session, "set_contact_note", map[string]any{"contact_id": "ana", "note": "likes big dogs"})
	if res.IsError || structured(t, res)["note"] != "likes big dogs" {
		t.Fatalf("note: %#v", structured(t, res))
	}
	res = call(t, f.session, "list_contacts_by_tag", map[string]any{"tag": "RESCUE"})
	people := items(t, structured(t, res), "contacts")
	if len(people) != 1 || people[0].(map[string]any)["contact_id"] != "ana" {
		t.Fatalf("people: %#v", people)
	}
	if !strings.Contains(resultText(t, res), "likes big dogs") {
		t.Fatalf("list note:\n%s", resultText(t, res))
	}

	res = call(t, f.session, "list_chats", map[string]any{"contact_tag": "rescue"})
	text = resultText(t, res)
	if !strings.Contains(text, "ana") || !strings.Contains(text, "Transport") || strings.Contains(text, "Andrei") {
		t.Fatalf("filtered chats:\n%s", text)
	}
	res = call(t, f.session, "list_chats", map[string]any{"contact_tag": "rescue", "filter": "individual"})
	text = resultText(t, res)
	if strings.Contains(text, "Transport") || !strings.Contains(text, "ana") {
		t.Fatalf("individual filter:\n%s", text)
	}
	res = call(t, f.session, "unread_digest", map[string]any{"contact_tag": "rescue"})
	if res.IsError || structured(t, res)["contact_tag"] != "rescue" {
		t.Fatalf("digest: %s", resultText(t, res))
	}
	if strings.Contains(resultText(t, res), "Andrei") {
		t.Fatalf("digest included an untagged chat:\n%s", resultText(t, res))
	}

	res = call(t, f.session, "reject_tag_suggestion", map[string]any{"ids": []any{suggestionArg(mihai)}})
	if res.IsError {
		t.Fatalf("reject: %s", resultText(t, res))
	}
	res = call(t, f.session, "suggest_contact_tags", map[string]any{"contact_id": "mihai"})
	if strings.Contains(resultText(t, res), "adoptator") {
		t.Fatalf("rejected proposal returned:\n%s", resultText(t, res))
	}
	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "mihai"})
	if strings.Contains(resultText(t, res), "adoptator") {
		t.Fatalf("rejected tag was applied:\n%s", resultText(t, res))
	}

	res = call(t, f.session, "set_contact_tag", map[string]any{"contact_id": "missing", "tag": "rescue"})
	if !res.IsError || !strings.Contains(resultText(t, res), "not found") {
		t.Fatalf("missing contact: %s", resultText(t, res))
	}
	res = call(t, f.session, "list_chats", map[string]any{"contact_tag": "bad!"})
	if !res.IsError {
		t.Fatal("bad contact tag accepted")
	}
	res = call(t, f.session, "unread_digest", map[string]any{"contact_tag": "bad!"})
	if !res.IsError {
		t.Fatal("bad digest tag accepted")
	}
	res = call(t, f.session, "set_contact_note", map[string]any{"contact_id": "ana", "note": " "})
	if res.IsError {
		t.Fatalf("clear note: %s", resultText(t, res))
	}
	if note, ok := structured(t, res)["note"]; ok && note != "" {
		t.Fatalf("note remained: %#v", structured(t, res))
	}
}

func findSuggestion(t *testing.T, res *mcp.CallToolResult, contact, tag string) (map[string]any, bool) {
	t.Helper()
	if res.IsError {
		t.Fatalf("suggestions: %s", resultText(t, res))
	}
	for _, raw := range items(t, structured(t, res), "suggestions") {
		item, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("suggestion is %T", raw)
		}
		if item["contact_id"] == contact && item["tag"] == tag {
			return item, true
		}
	}
	return nil, false
}

func suggestionArg(item map[string]any) int64 {
	return int64(item["id"].(float64))
}
