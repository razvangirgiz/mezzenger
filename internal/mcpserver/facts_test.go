package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestContactProfileTools(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	if err := f.store.UpsertChat(ctx, store.Chat{
		ID: "ana", Kind: "individual", Name: "Ana Maria", FBThreadKey: 99, LastActivity: testBase + 20*testMin,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "m4", SenderID: "ana", TS: testBase + 20*testMin, Text: "Cât costă transportul?", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertContact(ctx, "quiet", "Liniște"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertContact(ctx, "zsofia", "Zsófia"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetContactTag(ctx, "ana", "rescue"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.SetContactNote(ctx, "ana", "likes big dogs"); err != nil {
		t.Fatal(err)
	}

	res := call(t, f.session, "upsert_contact_fact", map[string]any{
		"contact_id":        "ana",
		"kind":              "next_step",
		"text":              "  sună   înapoi ",
		"source_chat_id":    "ana",
		"source_message_id": "m4",
	})
	if res.IsError {
		t.Fatalf("record: %s", resultText(t, res))
	}
	wrote := structured(t, res)
	if wrote["outcome"] != "created" {
		t.Fatalf("outcome: %#v", wrote)
	}
	fact := wrote["fact"].(map[string]any)
	factID := int64(fact["id"].(float64))
	if fact["text"] != "sună înapoi" || fact["kind"] != "next_step" || fact["source_message_id"] != "m4" {
		t.Fatalf("fact: %#v", fact)
	}
	res = call(t, f.session, "upsert_contact_fact", map[string]any{
		"contact_id": "ana",
		"kind":       "next_step",
		"text":       "sună înapoi",
	})
	if res.IsError || structured(t, res)["outcome"] != "unchanged" {
		t.Fatalf("duplicate: %s", resultText(t, res))
	}
	if int64(structured(t, res)["fact"].(map[string]any)["id"].(float64)) != factID {
		t.Fatalf("duplicate id: %s", resultText(t, res))
	}
	res = call(t, f.session, "upsert_contact_fact", map[string]any{
		"contact_id": "ana",
		"kind":       "asked_about",
		"text":       "un cățel",
	})
	if res.IsError {
		t.Fatalf("asked: %s", resultText(t, res))
	}
	res = call(t, f.session, "upsert_contact_fact", map[string]any{
		"contact_id": "zsofia",
		"kind":       "promised",
		"text":       "a promis un cățel",
	})
	if res.IsError || !strings.Contains(resultText(t, res), "cățel") {
		t.Fatalf("unicode fact: %s", resultText(t, res))
	}

	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "ana"})
	if res.IsError {
		t.Fatalf("profile: %s", resultText(t, res))
	}
	text := resultText(t, res)
	for _, want := range []string{"Ana Pop", "fb_id: 99", "Ana Maria", "Transport", "rescue (manual)", "likes big dogs", "sună înapoi", "un cățel", "price_question", "You:"} {
		if !strings.Contains(text, want) {
			t.Fatalf("profile text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Plecăm") {
		t.Fatalf("profile included another person's group message:\n%s", text)
	}
	body := structured(t, res)
	if body["fb_id"] != "99" || body["name"] != "Ana Pop" {
		t.Fatalf("identity: %#v", body)
	}
	aliases := items(t, body, "aliases")
	if len(aliases) != 1 || aliases[0] != "Ana Maria" {
		t.Fatalf("aliases: %#v", aliases)
	}
	groups := items(t, body, "groups")
	if len(groups) != 1 || groups[0].(map[string]any)["chat_id"] != "200" {
		t.Fatalf("groups: %#v", groups)
	}
	steps := items(t, body, "open_next_steps")
	if len(steps) != 1 || steps[0].(map[string]any)["text"] != "sună înapoi" {
		t.Fatalf("open next steps: %#v", steps)
	}
	facts := items(t, body, "open_facts")
	if len(facts) != 2 {
		t.Fatalf("open facts: %#v", facts)
	}
	signals := body["signals"].(map[string]any)
	if signals["last_intent"] != "price_question" || signals["last_from_me"] != false || number(t, signals, "unread_messages") < 1 {
		t.Fatalf("signals: %#v", signals)
	}
	recent := items(t, body, "recent_messages")
	if len(recent) == 0 {
		t.Fatal("recent messages empty")
	}
	last := recent[len(recent)-1].(map[string]any)
	if last["text"] != "Cât costă transportul?" || last["from_me"] != false {
		t.Fatalf("last recent: %#v", last)
	}

	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "quiet"})
	if res.IsError {
		t.Fatalf("quiet: %s", resultText(t, res))
	}
	quiet := structured(t, res)
	if quiet["name"] != "Liniște" || len(items(t, quiet, "recent_messages")) != 0 || len(items(t, quiet, "open_facts")) != 0 {
		t.Fatalf("quiet profile: %#v", quiet)
	}
	if number(t, quiet["signals"].(map[string]any), "unread_messages") != 0 {
		t.Fatalf("quiet signals: %#v", quiet["signals"])
	}
	res = call(t, f.session, "upsert_contact_fact", map[string]any{
		"contact_id": "quiet",
		"kind":       "next_step",
		"text":       "confirmă transportul",
	})
	if res.IsError {
		t.Fatalf("quiet step: %s", resultText(t, res))
	}

	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "zsofia"})
	if res.IsError || !strings.Contains(resultText(t, res), "Zsófia") || !strings.Contains(resultText(t, res), "a promis un cățel") {
		t.Fatalf("unicode profile:\n%s", resultText(t, res))
	}

	res = call(t, f.session, "list_open_next_steps", map[string]any{})
	if res.IsError {
		t.Fatalf("list: %s", resultText(t, res))
	}
	people := items(t, structured(t, res), "contacts")
	if len(people) != 2 {
		t.Fatalf("waiting: %#v\n%s", people, resultText(t, res))
	}
	ids := personIDs(t, people)
	if !strings.Contains(ids, "ana") || !strings.Contains(ids, "quiet") || strings.Contains(ids, "zsofia") {
		t.Fatalf("waiting ids: %s", ids)
	}

	res = call(t, f.session, "resolve_next_step", map[string]any{"contact_id": "ana", "fact_id": factID})
	if res.IsError || structured(t, res)["outcome"] != "resolved" {
		t.Fatalf("resolve: %s", resultText(t, res))
	}
	res = call(t, f.session, "resolve_next_step", map[string]any{"contact_id": "ana", "fact_id": factID})
	if res.IsError || structured(t, res)["outcome"] != "already_resolved" {
		t.Fatalf("resolve again: %s", resultText(t, res))
	}
	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "ana"})
	if len(items(t, structured(t, res), "open_next_steps")) != 0 || len(items(t, structured(t, res), "resolved_facts")) != 1 {
		t.Fatalf("profile after close:\n%s", resultText(t, res))
	}
	res = call(t, f.session, "list_open_next_steps", map[string]any{})
	people = items(t, structured(t, res), "contacts")
	if personIDs(t, people) != "quiet" {
		t.Fatalf("list after close: %s", personIDs(t, people))
	}

	res = call(t, f.session, "upsert_contact_fact", map[string]any{"contact_id": "missing", "kind": "detail", "text": "x"})
	if !res.IsError || !strings.Contains(resultText(t, res), "not found") {
		t.Fatalf("missing contact: %s", resultText(t, res))
	}
	res = call(t, f.session, "resolve_next_step", map[string]any{"contact_id": "quiet", "fact_id": factID})
	if !res.IsError || !strings.Contains(resultText(t, res), "not found") {
		t.Fatalf("wrong contact: %s", resultText(t, res))
	}
	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "quiet"})
	if len(items(t, structured(t, res), "open_next_steps")) != 1 {
		t.Fatalf("wrong contact closed the step:\n%s", resultText(t, res))
	}
	res = call(t, f.session, "upsert_contact_fact", map[string]any{
		"contact_id": "ana", "kind": "detail", "text": "x", "source_chat_id": "ana", "source_message_id": "missing",
	})
	if !res.IsError || !strings.Contains(resultText(t, res), "not found") {
		t.Fatalf("missing message: %s", resultText(t, res))
	}
	res = call(t, f.session, "get_contact", map[string]any{"contact_id": "nope"})
	if !res.IsError || !strings.Contains(resultText(t, res), "not found") {
		t.Fatalf("missing profile: %s", resultText(t, res))
	}
}

func personIDs(t *testing.T, people []any) string {
	t.Helper()
	ids := make([]string, len(people))
	for i, raw := range people {
		ids[i] = raw.(map[string]any)["contact_id"].(string)
	}
	return strings.Join(ids, ",")
}
