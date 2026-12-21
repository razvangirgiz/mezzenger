package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func peopleFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t)
	for id, name := range map[string]string{
		"fbp:701": "Livia Quartz", "fbp:702": "Livia Quartz", "fbp:703": "Basile Demo",
		"p:old-quill": "Livia Quartz",
	} {
		if err := f.store.UpsertContact(ctx, id, name); err != nil {
			t.Fatal(err)
		}
	}
	for i, row := range []struct{ chat, person, title string }{
		{"fb:archive:47", "p:old-quill", "Livia Sable"},
		{"fb:live:701", "fbp:701", "Livia Quartz"},
		{"fb:live:702", "fbp:702", "Livia Quartz"},
		{"sealed", "fbp:701", "Silent Alias"},
		{"muted", "fbp:701", "Quiet Alias"},
	} {
		if err := f.store.UpsertChat(ctx, store.Chat{ID: row.chat, Name: row.title, Kind: "individual", LastActivity: testBase + int64(i)}); err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpsertParticipants(ctx, row.chat, []store.Contact{{ID: row.person}}); err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpsertMessages(ctx, []store.Message{{ChatID: row.chat, ID: "same", SenderID: row.person, TS: testBase, Text: "garden", Kind: "text"}}); err != nil {
			t.Fatal(err)
		}
	}
	// Confirm the archive identity via a live endpoint. Keep the separate
	// historical conversation above for alias and cross-chat cursor checks.
	const endpoint = "fb:live:701@msgr"
	if err := f.store.UpsertChat(ctx, store.Chat{ID: endpoint, Kind: "individual", Name: "Livia Quartz", FBThreadKey: 701}); err != nil {
		t.Fatal(err)
	}
	if linked, err := f.store.LinkChat(ctx, "fb:archive:47", endpoint); err != nil || len(linked.IdentityLinks) != 1 {
		t.Fatalf("seed link: %v, %v", linked, err)
	}
	for chat, label := range map[string]string{"sealed": "private", "muted": "no-catchup"} {
		if _, err := f.store.SetChatLabel(ctx, chat, label); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestContactLookupRelationshipEvidence(t *testing.T) {
	f := peopleFixture(t)
	ctx := context.Background()
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "fb:archive:47", ID: "claim", SenderID: "p:old-quill", TS: 101, Text: "Ma sœur s’appelle Solène.", Kind: "text"},
		{ChatID: "fb:live:701", ID: "other", SenderID: "fbp:701", TS: 102, Text: "Basile, mon frère, vient demain.", Kind: "text"},
		{ChatID: "fb:live:701", ID: "own", SenderID: "owner", FromMe: true, TS: 103, Text: "My sister is Mine.", Kind: "text"},
		{ChatID: "fb:live:701", ID: "unsent", SenderID: "fbp:701", TS: 104, Text: "My sister is Hidden.", Kind: "unsent"},
		{ChatID: "fb:live:702", ID: "twin", SenderID: "fbp:702", TS: 105, Text: "My sister is Else.", Kind: "text"},
		{ChatID: "muted", ID: "mute", SenderID: "fbp:701", TS: 106, Text: "My sister is Hush.", Kind: "text"},
		{ChatID: "sealed", ID: "secret", SenderID: "fbp:701", TS: 107, Text: "My sister is Secret.", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tool, input, query, rel, name, chat, msg string }{
		{"find_contact", "query", "sora Liviei Sable", "sister", "Solène", "fb:archive:47", "claim"},
		{"find_contacts", "name", "brother of Old Quill", "brother", "Basile", "fb:live:701", "other"},
	} {
		res := call(t, f.session, tc.tool, map[string]any{tc.input: tc.query, "kind": "person"})
		out := structured(t, res)
		if len(items(t, out, "matches")) != 0 || len(items(t, out, "mentions")) != 1 {
			t.Fatalf("a mention is not a profile: %v", out)
		}
		m := items(t, out, "mentions")[0].(map[string]any)
		e := m["evidence"].(map[string]any)
		if m["name"] != tc.name || m["relation"] != tc.rel || m["contact_id"] != nil || m["chat_id"] != nil || m["anchor_contact_id"] != "fbp:701" ||
			e["source_chat_id"] != tc.chat || e["source_message_id"] != tc.msg || e["sender_id"] != "fbp:701" || !strings.Contains(resultText(t, res), tc.name) || !strings.Contains(resultText(t, res), tc.msg) {
			t.Fatalf("weak or misleading evidence: %v / %s", out, resultText(t, res))
		}
	}
	for _, args := range []map[string]any{{"query": "sora Liviei Sable", "kind": "group"}, {"query": "sora Liviei Sable", "tag": "crew"}, {"query": "sora lui Missing"}, {"query": "sora lui Silent Alias"}} {
		res := call(t, f.session, "find_contacts", args)
		if out := structured(t, res); out["mentions"] != nil || len(items(t, out, "matches")) != 0 {
			t.Fatalf("unexpected disclosure: %v", out)
		}
	}
}

func TestContactLookupDescriptionsAndAliases(t *testing.T) {
	f := peopleFixture(t)
	ctx := context.Background()
	if _, _, err := f.store.SetContactNote(ctx, "fbp:703", "Repară ceasuri mecanice"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetContactTag(ctx, "fbp:703", "crew"); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ chat, text string }{
		{"fb:archive:47", "Fratele Liviei Sable"},
		{"sealed", "Tainele trupei"},
		{"muted", "Pianist amator"},
	} {
		if _, err := f.store.UpsertContactFact(ctx, store.FactInput{ContactID: "fbp:703", Kind: "detail", Text: row.text, SourceChatID: row.chat, SourceMessageID: "same"}); err != nil {
			t.Fatal(err)
		}
	}
	for q, want := range map[string]string{"ceasuri mecanice": "note", "brother of Livia Sable": "fact", "Old Quill": "alias", "Livia Sable": "alias"} {
		args := map[string]any{"query": q}
		if want != "alias" {
			args["tag"] = "#crew"
		}
		res := call(t, f.session, "find_contacts", args)
		ms := items(t, structured(t, res), "matches")
		if len(ms) != 1 {
			t.Fatalf("%s: %v", q, ms)
		}
		m := ms[0].(map[string]any)
		ev := m["evidence"].(map[string]any)
		if ev["kind"] != want || !strings.Contains(resultText(t, res), ev["text"].(string)) {
			t.Fatalf("%s: %v", q, m)
		}
		if want == "fact" && (ev["source_chat_id"] != "fb:archive:47" || ev["source_message_id"] != "same" || ev["fact_id"] == nil) {
			t.Fatalf("lost provenance: %v", ev)
		}
		if want == "alias" && (m["contact_id"] != "fbp:701" || len(items(t, m, "search_chat_ids")) != 2) {
			t.Fatalf("alias: %v", m)
		}
	}
	for _, q := range []string{"tainele trupei", "pianist amator", "quiet alias", "silent alias"} {
		out := structured(t, call(t, f.session, "find_contacts", map[string]any{"name": q}))
		if len(items(t, out, "matches")) != 0 {
			t.Fatalf("private source: %v", out)
		}
	}
}

func TestConfirmedSearchContinuity(t *testing.T) {
	f := peopleFixture(t)
	for _, scope := range []any{"fb:archive:47", "fb:live:701", "Livia Sable", "p:old-quill", []string{"fb:archive:47", "fb:live:701"}} {
		for _, tool := range []string{"search_messages", "search"} {
			args := map[string]any{"query": "garden", "chat_id": scope}
			if tool == "search" {
				args["match"] = "words"
			}
			res := call(t, f.session, tool, args)
			if res.IsError {
				t.Fatalf("%v: %s", scope, resultText(t, res))
			}
			ms := items(t, structured(t, res), "matches")
			if len(ms) != 2 || ms[0].(map[string]any)["chat_id"] != "fb:live:701" || ms[1].(map[string]any)["chat_id"] != "fb:archive:47" {
				t.Fatalf("%s %v: wrong scope or lost provenance: %v", tool, scope, ms)
			}
		}
	}
	amb := call(t, f.session, "search", map[string]any{"query": "garden", "chat_id": "Livia Quartz"})
	if !amb.IsError || !strings.Contains(resultText(t, amb), "ambiguous") || strings.Contains(resultText(t, amb), "sealed") {
		t.Fatalf("homonyms: %s", resultText(t, amb))
	}
	one := call(t, f.session, "read_messages", map[string]any{"chat_id": "fb:archive:47"})
	if n := len(items(t, structured(t, one), "messages")); n != 1 {
		t.Fatalf("single chat widened to %d messages", n)
	}
	for _, chat := range []string{"sealed", "muted", "fb:live:702"} {
		out := structured(t, call(t, f.session, "search_messages", map[string]any{"query": "garden", "chat_id": chat}))
		if ms := items(t, out, "matches"); len(ms) != 1 || ms[0].(map[string]any)["chat_id"] != chat {
			t.Fatalf("explicit scope widened: %v", out)
		}
	}
	page := structured(t, call(t, f.session, "search_messages", map[string]any{"query": "garden", "chat_id": "fb:live:701", "limit": 1}))
	next := structured(t, call(t, f.session, "search_messages", map[string]any{"query": "garden", "chat_id": "fb:live:701", "cursor": page["next_cursor"]}))
	if page["has_more"] != true || !strings.Contains(fmt.Sprint(next), "fb:archive:47") {
		t.Fatalf("cross-chat cursor: %v / %v", page, next)
	}
}
