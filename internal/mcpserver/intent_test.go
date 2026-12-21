package mcpserver

import (
	"strings"
	"testing"
)

func TestIntentFilterOnReads(t *testing.T) {
	f := newFixture(t)
	f.seed(t)

	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "ana", "intent": "price_question"})
	if res.IsError {
		t.Fatalf("read_messages: %s", resultText(t, res))
	}
	text := resultText(t, res)
	if !strings.Contains(text, "factura") || strings.Contains(text, "Mulțumesc") {
		t.Fatalf("price filter:\n%s", text)
	}
	if !strings.Contains(text, "[price_question]") {
		t.Fatalf("intent note missing:\n%s", text)
	}
	msgs := items(t, structured(t, res), "messages")
	if len(msgs) != 1 || msgs[0].(map[string]any)["intent"] != "price_question" {
		t.Fatalf("structured: %#v", msgs)
	}

	res = call(t, f.session, "read_messages", map[string]any{"chat_id": "ana", "intent": "nope"})
	if !res.IsError || !strings.Contains(resultText(t, res), "adoption_request") {
		t.Fatalf("invalid intent: %s", resultText(t, res))
	}

	res = call(t, f.session, "search_messages", map[string]any{"query": "factura", "intent": "other"})
	if res.IsError {
		t.Fatalf("search: %s", resultText(t, res))
	}
	if !strings.Contains(resultText(t, res), "No matches") {
		t.Fatalf("other filter kept the invoice:\n%s", resultText(t, res))
	}
	res = call(t, f.session, "search_messages", map[string]any{"query": "factura", "intent": "price_question"})
	if !strings.Contains(resultText(t, res), "factura") || !strings.Contains(resultText(t, res), "[price_question]") {
		t.Fatalf("search price:\n%s", resultText(t, res))
	}

	res = call(t, f.session, "feed", map[string]any{"intent": "price_question"})
	if res.IsError {
		t.Fatalf("feed: %s", resultText(t, res))
	}
	feed := items(t, structured(t, res), "messages")
	if len(feed) != 1 || feed[0].(map[string]any)["message_id"] != "m1" {
		t.Fatalf("feed filter: %#v", feed)
	}

	res = call(t, f.session, "get_message", map[string]any{"chat_id": "ana", "message_id": "m1"})
	if res.IsError {
		t.Fatalf("get_message: %s", resultText(t, res))
	}
	got := resultText(t, res)
	if !strings.Contains(got, "intent=price_question") {
		t.Fatalf("get_message intent:\n%s", got)
	}
}
