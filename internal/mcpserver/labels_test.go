package mcpserver

import (
	"strings"
	"testing"
)

func TestChatLabels(t *testing.T) {
	f := newFixture(t)
	f.seed(t)

	res := call(t, f.session, "set_chat_label", map[string]any{"chat_id": "ana", "label": "Adopters"})
	if res.IsError {
		t.Fatalf("set: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["label"] != "adopters" {
		t.Fatalf("normalized: %#v", out)
	}
	if strings.Join(stringList(t, out["labels"]), ",") != "adopters" {
		t.Fatalf("labels: %#v", out["labels"])
	}
	res = call(t, f.session, "set_chat_label", map[string]any{"chat_id": "ana", "label": "hot leads"})
	if res.IsError {
		t.Fatalf("second set: %s", resultText(t, res))
	}
	res = call(t, f.session, "set_chat_label", map[string]any{"chat_id": "200", "label": "leads"})
	if res.IsError {
		t.Fatalf("group set: %s", resultText(t, res))
	}

	res = call(t, f.session, "list_chats", map[string]any{"label": "adopters"})
	if res.IsError {
		t.Fatalf("list: %s", resultText(t, res))
	}
	text := resultText(t, res)
	if !strings.Contains(text, "ana") || !strings.Contains(text, "labels=adopters,hot-leads") || strings.Contains(text, "Transport") {
		t.Fatalf("labeled list:\n%s", text)
	}
	chats := items(t, structured(t, res), "chats")
	if len(chats) != 1 {
		t.Fatalf("chats: %#v", chats)
	}

	res = call(t, f.session, "list_chats", map[string]any{"label": "adopters", "filter": "groups"})
	if res.IsError {
		t.Fatalf("combined filter: %s", resultText(t, res))
	}
	if resultText(t, res) != "No conversations." {
		t.Fatalf("group and label:\n%s", resultText(t, res))
	}

	res = call(t, f.session, "remove_chat_label", map[string]any{"chat_id": "ana", "label": "adopters"})
	if res.IsError {
		t.Fatalf("remove: %s", resultText(t, res))
	}
	if strings.Join(stringList(t, structured(t, res)["labels"]), ",") != "hot-leads" {
		t.Fatalf("after remove: %#v", structured(t, res))
	}
	res = call(t, f.session, "remove_chat_label", map[string]any{"chat_id": "ana", "label": "adopters"})
	if res.IsError {
		t.Fatalf("second remove: %s", resultText(t, res))
	}

	res = call(t, f.session, "set_chat_label", map[string]any{"chat_id": "nope", "label": "adopters"})
	if !res.IsError || !strings.Contains(resultText(t, res), "not found") {
		t.Fatalf("missing chat: %s", resultText(t, res))
	}
	res = call(t, f.session, "set_chat_label", map[string]any{"chat_id": "ana", "label": "bad!"})
	if !res.IsError || !strings.Contains(resultText(t, res), "ASCII") {
		t.Fatalf("punctuation: %s", resultText(t, res))
	}
	res = call(t, f.session, "set_chat_label", map[string]any{"chat_id": "ana", "label": "adopție"})
	if !res.IsError || !strings.Contains(resultText(t, res), "ASCII") {
		t.Fatalf("diacritic: %s", resultText(t, res))
	}
}

func stringList(t *testing.T, raw any) []string {
	t.Helper()
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("labels are %T", raw)
	}
	out := make([]string, len(list))
	for i, item := range list {
		out[i], ok = item.(string)
		if !ok {
			t.Fatalf("label %d is %T", i, item)
		}
	}
	return out
}
