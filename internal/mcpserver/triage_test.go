package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestTriageInboxTool(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	res := call(t, f.session, "triage_inbox", map[string]any{})
	if res.IsError {
		t.Fatalf("empty: %s", resultText(t, res))
	}
	if number(t, structured(t, res), "classified") != 0 || len(items(t, structured(t, res), "suggestions")) != 0 {
		t.Fatalf("empty inbox: %s", resultText(t, res))
	}

	if err := f.store.UpsertContact(ctx, "ion", "Ion Pop"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "ion", Kind: "individual", Name: "Ion Pop", LastActivity: 3, LastRead: 0}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ion", ID: "1", SenderID: "ion", TS: 1, Text: "How much is the fee?", Kind: "text"},
		{ChatID: "ion", ID: "2", SenderID: "ion", TS: 2, Text: "Cât costă?", Kind: "text"},
		{ChatID: "ion", ID: "3", SenderID: "ion", TS: 3, Text: "what is the price?", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}

	res = call(t, f.session, "triage_inbox", map[string]any{"scope": "recent"})
	if res.IsError {
		t.Fatalf("triage: %s", resultText(t, res))
	}
	body := structured(t, res)
	if body["scope"] != "recent" || number(t, body, "classified") != 0 {
		t.Fatalf("scan: %#v", body)
	}
	intents := items(t, body, "intents")
	if len(intents) != 1 || intents[0].(map[string]any)["intent"] != "price_question" || number(t, intents[0].(map[string]any), "count") != 3 {
		t.Fatalf("intents: %#v", intents)
	}
	chats := items(t, body, "chats")
	if len(chats) != 1 || chats[0].(map[string]any)["intent"] != "price_question" {
		t.Fatalf("chats: %#v", chats)
	}
	contacts := items(t, body, "contacts")
	if len(contacts) != 1 || contacts[0].(map[string]any)["signal"] != "price_question" || contacts[0].(map[string]any)["name"] != "Ion Pop" {
		t.Fatalf("contacts: %#v", contacts)
	}
	buyer, ok := findSuggestion(t, res, "ion", "buyer")
	if !ok || !strings.Contains(buyer["reason"].(string), "price_question") {
		t.Fatalf("buyer proposal:\n%s", resultText(t, res))
	}
	if _, ok = findSuggestion(t, res, "ion", "personal"); ok {
		t.Fatal("personal was suggested")
	}
	text := resultText(t, res)
	if !strings.Contains(text, "accept_tag_suggestion") {
		t.Fatalf("triage text:\n%s", text)
	}

	profile := call(t, f.session, "get_contact", map[string]any{"contact_id": "ion"})
	if profile.IsError || strings.Contains(resultText(t, profile), "buyer") {
		t.Fatalf("suggestion became a tag:\n%s", resultText(t, profile))
	}
	signals := structured(t, profile)["signals"].(map[string]any)
	if signals["last_intent"] != "price_question" {
		t.Fatalf("get_contact last_intent: %#v", signals)
	}

	listed := call(t, f.session, "list_chats", map[string]any{})
	if listed.IsError || !strings.Contains(resultText(t, listed), "[price_question]") {
		t.Fatalf("list_chats:\n%s", resultText(t, listed))
	}
	listedChats := items(t, structured(t, listed), "chats")
	if len(listedChats) != 1 || listedChats[0].(map[string]any)["intent"] != "price_question" {
		t.Fatalf("list_chats intent: %#v", listedChats)
	}
	digest := call(t, f.session, "unread_digest", map[string]any{})
	if digest.IsError || !strings.Contains(resultText(t, digest), "[price_question]") {
		t.Fatalf("digest:\n%s", resultText(t, digest))
	}
	preview := items(t, structured(t, digest), "items")[0].(map[string]any)["preview"].(map[string]any)
	if preview["intent"] != "price_question" {
		t.Fatalf("digest preview: %#v", preview)
	}

	id := buyer["id"]
	again := call(t, f.session, "triage_inbox", map[string]any{})
	if again.IsError || number(t, structured(t, again), "classified") != 0 {
		t.Fatalf("second triage: %s", resultText(t, again))
	}
	buyerAgain, ok := findSuggestion(t, again, "ion", "buyer")
	if !ok || buyerAgain["id"] != id || len(items(t, structured(t, again), "suggestions")) != 1 {
		t.Fatalf("duplicate proposal:\n%s", resultText(t, again))
	}

	accepted := call(t, f.session, "accept_tag_suggestion", map[string]any{"id": suggestionArg(buyer)})
	if accepted.IsError || !strings.Contains(resultText(t, accepted), "accepted") {
		t.Fatalf("accept: %s", resultText(t, accepted))
	}
	profile = call(t, f.session, "get_contact", map[string]any{"contact_id": "ion"})
	if !strings.Contains(resultText(t, profile), "buyer (suggested_accepted)") {
		t.Fatalf("tag after accept:\n%s", resultText(t, profile))
	}

	bad := call(t, f.session, "triage_inbox", map[string]any{"scope": "all"})
	if !bad.IsError || !strings.Contains(resultText(t, bad), "recent") {
		t.Fatalf("bad scope: %s", resultText(t, bad))
	}
}

func TestTriageSpamAndScheduling(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.store.UpsertContact(ctx, "spam", "Spammer"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertContact(ctx, "ana", "Ana"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "spam", Kind: "individual", Name: "Spammer", LastActivity: 3, LastRead: 3}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "ana", Kind: "individual", Name: "Ana", LastActivity: 2, LastRead: 2}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "spam", ID: "1", SenderID: "spam", TS: 1, Text: "click here adopt this dog you won", Kind: "text"},
		{ChatID: "spam", ID: "2", SenderID: "spam", TS: 2, Text: "free money how much is the price", Kind: "text"},
		{ChatID: "spam", ID: "3", SenderID: "spam", TS: 3, Text: "hello", Kind: "text"},
		{ChatID: "ana", ID: "1", SenderID: "ana", TS: 1, Text: "this is just personal", Kind: "text"},
		{ChatID: "ana", ID: "2", SenderID: "ana", TS: 2, Text: "see you tomorrow", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}

	unread := call(t, f.session, "triage_inbox", map[string]any{"scope": "unread"})
	if unread.IsError || len(items(t, structured(t, unread), "suggestions")) != 0 || len(items(t, structured(t, unread), "chats")) != 0 {
		t.Fatalf("read inbox: %s", resultText(t, unread))
	}

	res := call(t, f.session, "triage_inbox", map[string]any{"scope": "recent"})
	if res.IsError {
		t.Fatalf("triage: %s", resultText(t, res))
	}
	if len(items(t, structured(t, res), "suggestions")) != 0 {
		t.Fatalf("spam or scheduling suggested a tag:\n%s", resultText(t, res))
	}
	signals := map[string]string{}
	for _, raw := range items(t, structured(t, res), "contacts") {
		item := raw.(map[string]any)
		signals[item["contact_id"].(string)] = item["signal"].(string)
	}
	if signals["spam"] != "spam" || signals["ana"] != "scheduling" {
		t.Fatalf("signals: %#v\n%s", signals, resultText(t, res))
	}
	for _, raw := range items(t, structured(t, res), "suggestions") {
		if raw.(map[string]any)["tag"] == "personal" || raw.(map[string]any)["tag"] == "buyer" {
			t.Fatalf("unwanted tag: %#v", raw)
		}
	}
}
