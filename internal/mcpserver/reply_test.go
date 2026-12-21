package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/intent"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestSuggestReplyContext(t *testing.T) {
	f := newFixture(t)
	seedReplyChat(t, f)
	res := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	if res.IsError {
		t.Fatalf("suggest_reply: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["mode"] != "no_model" || out["sent"] != false {
		t.Fatalf("mode: %#v", out)
	}
	ctx := contextOf(t, out)
	if ctx["chat_id"] != "ioana" || ctx["intent"] != "price_question" || ctx["target_message_id"] != "p3" {
		t.Fatalf("chat: %#v", ctx)
	}
	if ctx["truncated"] == true {
		t.Fatalf("short chat truncated: %#v", ctx)
	}
	contact := ctx["contact"].(map[string]any)
	if contact["id"] != "ioana" || contact["name"] != "Ioana Pop" || contact["note"] != "preferă Cluj" || contact["last_intent"] != "price_question" {
		t.Fatalf("contact: %#v", contact)
	}
	tags := items(t, contact, "tags")
	if len(tags) != 1 || tags[0] != "rescue" {
		t.Fatalf("tags: %#v", tags)
	}
	if !factText(t, contact, "facts", "transport 150 lei") || !factText(t, contact, "next_steps", "sună înapoi") {
		t.Fatalf("facts: %#v", contact)
	}
	msgs := items(t, ctx, "messages")
	if len(msgs) != 4 {
		t.Fatalf("messages: %#v", msgs)
	}
	wantText := []string{"Bună", "Salut", "谢谢", "你好, Cât costă transportul?"}
	wantIDs := []string{"p1", "p2", "p2b", "p3"}
	for i, msg := range msgs {
		got := msg.(map[string]any)
		if got["id"] != wantIDs[i] || got["text"] != wantText[i] {
			t.Fatalf("message %d: %#v", i, got)
		}
	}
	if msgs[1].(map[string]any)["from_me"] != true || msgs[3].(map[string]any)["intent"] != "price_question" {
		t.Fatalf("flags: %#v", msgs)
	}
	if msgs[3].(map[string]any)["sender_name"] != "Ioana Pop" {
		t.Fatalf("sender: %#v", msgs[3])
	}
	drafts := items(t, out, "drafts")
	if len(drafts) != 1 {
		t.Fatalf("drafts: %#v", drafts)
	}
	draft := drafts[0].(map[string]any)
	if draft["source"] != "template" || draft["needs_input"] != true || draft["text"] != "" {
		t.Fatalf("template copied a fact or invented a sentence: %#v", draft)
	}
	if strings.Contains(draft["text"].(string), "150") || draft["rejected"] != nil {
		t.Fatalf("template draft: %#v", draft)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "Nothing was sent") || !strings.Contains(text, "template") {
		t.Fatalf("text: %s", text)
	}
	if strings.Contains(text, "cod-secret-plecam") {
		t.Fatalf("other chat leaked into the text: %s", text)
	}
}

func TestSuggestReplyNoModelGaps(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mustReplyChat(t, f, "ioana", "Ioana Pop")
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ioana", ID: "q1", SenderID: "ioana", TS: testBase, Text: "Cât costă transportul?", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	if res.IsError {
		t.Fatalf("suggest_reply: %s", resultText(t, res))
	}
	draft := items(t, structured(t, res), "drafts")[0].(map[string]any)
	if draft["text"] != "Nu am prețul notat." || draft["source"] != "template" || draft["needs_input"] != true {
		t.Fatalf("missing price: %#v", draft)
	}
	if !hasMissing(t, draft, "price") || strings.ContainsAny(draft["text"].(string), "0123456789") {
		t.Fatalf("fabricated price: %#v", draft)
	}

	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ioana", ID: "q2", SenderID: "ioana", TS: testBase + testMin, Text: "tomorrow at your place", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	draft = items(t, structured(t, res), "drafts")[0].(map[string]any)
	if draft["text"] != "Nu am ora notată." || !hasMissing(t, draft, "time") {
		t.Fatalf("missing time: %#v", draft)
	}
	if strings.Contains(draft["text"].(string), "tomorrow") {
		t.Fatalf("template agreed to a day: %#v", draft)
	}

	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ioana", ID: "q3", SenderID: "ioana", TS: testBase + 2*testMin, Text: "looking for a dog", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	draft = items(t, structured(t, res), "drafts")[0].(map[string]any)
	if draft["text"] != "Spune-mi ce cauți." || !hasMissing(t, draft, "detail") {
		t.Fatalf("adoption: %#v", draft)
	}

	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ioana", ID: "q4", SenderID: "ioana", TS: testBase + 3*testMin, Text: "click here for a prize", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	draft = items(t, structured(t, res), "drafts")[0].(map[string]any)
	if draft["text"] != "" || draft["needs_input"] != false || !hasMissing(t, draft, "reply") {
		t.Fatalf("spam: %#v", draft)
	}
}

func TestSuggestReplyGenerator(t *testing.T) {
	hook := &fakeReplyGenerator{text: `{"drafts":[{"text":"Transportul e 150 lei."},{"text":"E 999 lei, ne vedem vineri."}]}`}
	f := newFixtureWithOptions(t, Options{ReplyGenerator: hook})
	seedReplyChat(t, f)
	ctx := context.Background()
	if err := f.store.UpsertContact(ctx, "zsofia", "Zsofia"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.UpsertContactFact(ctx, store.FactInput{ContactID: "zsofia", Kind: "detail", Text: "nu spune 777"}); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	if res.IsError {
		t.Fatalf("suggest_reply: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["mode"] != "draft" || out["sent"] != false {
		t.Fatalf("mode: %#v", out)
	}
	var given map[string]any
	if err := json.Unmarshal(hook.got, &given); err != nil {
		t.Fatalf("brief: %s", hook.got)
	}
	if _, ok := given["drafts"]; ok {
		t.Fatalf("hook received drafts, not only the brief: %s", hook.got)
	}
	if _, ok := given["mode"]; ok || given["sent"] != nil {
		t.Fatalf("hook received the tool envelope: %s", hook.got)
	}
	contact := given["contact"].(map[string]any)
	if contact["name"] != "Ioana Pop" || contact["note"] != "preferă Cluj" || contact["last_intent"] != "price_question" {
		t.Fatalf("brief contact: %#v", contact)
	}
	if !factText(t, contact, "facts", "transport 150 lei") || !factText(t, contact, "next_steps", "sună înapoi") {
		t.Fatalf("brief facts: %#v", contact)
	}
	if given["intent"] != "price_question" {
		t.Fatalf("brief intent: %#v", given["intent"])
	}
	msgs := items(t, given, "messages")
	if len(msgs) != 4 || msgs[3].(map[string]any)["text"] != "你好, Cât costă transportul?" {
		t.Fatalf("brief messages: %#v", msgs)
	}
	raw := string(hook.got)
	for _, leaked := range []string{"cod-secret-plecam", "nu spune 777", "777"} {
		if strings.Contains(raw, leaked) {
			t.Fatalf("brief contains %q: %s", leaked, raw)
		}
	}
	if !strings.Contains(raw, "Do not add a price") {
		t.Fatalf("brief has no grounding rule: %s", raw)
	}
	drafts := items(t, out, "drafts")
	if len(drafts) != 2 {
		t.Fatalf("drafts: %#v", drafts)
	}
	kept := drafts[0].(map[string]any)
	if kept["source"] != "model" || kept["text"] != "Transportul e 150 lei." || kept["ungrounded"] == true {
		t.Fatalf("grounded draft: %#v", kept)
	}
	rejected := drafts[1].(map[string]any)
	if rejected["text"] != "" || rejected["ungrounded"] != true || rejected["needs_input"] != true {
		t.Fatalf("ungrounded draft was left sendable: %#v", rejected)
	}
	if rejected["rejected"] != "E 999 lei, ne vedem vineri." || !hasMissing(t, rejected, "grounding") {
		t.Fatalf("rejected: %#v", rejected)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "do not send") || !strings.Contains(text, "999") {
		t.Fatalf("text should show the rejected draft: %s", text)
	}
}

func TestReplyTemplatesCoverIntents(t *testing.T) {
	for _, label := range intent.All() {
		if _, ok := replyTemplates[label]; !ok {
			t.Fatalf("no offline template for %s", label)
		}
	}
}

func TestSuggestReplyPartialNumber(t *testing.T) {
	hook := &fakeReplyGenerator{text: "e 15 lei"}
	f := newFixtureWithOptions(t, Options{ReplyGenerator: hook})
	seedReplyChat(t, f)
	res := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	if res.IsError {
		t.Fatalf("suggest_reply: %s", resultText(t, res))
	}
	draft := items(t, structured(t, res), "drafts")[0].(map[string]any)
	if draft["text"] != "" || draft["rejected"] != "e 15 lei" || draft["ungrounded"] != true {
		t.Fatalf("15 was treated as 150: %#v", draft)
	}
}

func TestSuggestReplyHookFailure(t *testing.T) {
	f := newFixtureWithOptions(t, Options{ReplyGenerator: &fakeReplyGenerator{err: errors.New("hook down")}})
	seedReplyChat(t, f)
	res := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	if res.IsError {
		t.Fatalf("failed hook should still return the brief: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["mode"] != "draft_error" || !strings.Contains(out["draft_error"].(string), "hook down") {
		t.Fatalf("hook error: %#v", out)
	}
	ctx := contextOf(t, out)
	if ctx["intent"] != "price_question" {
		t.Fatalf("context lost: %#v", ctx)
	}
	draft := items(t, out, "drafts")[0].(map[string]any)
	if draft["source"] != "template" || draft["text"] != "" {
		t.Fatalf("fallback draft: %#v", draft)
	}

	script := filepath.Join(t.TempDir(), "reply.sh")
	body := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"drafts\":[{\"text\":\"Am notat.\"}]}'\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := newFixtureWithOptions(t, Options{ReplyGenerator: commandReplyGenerator{command: script}})
	seedReplyChat(t, cmd)
	res = call(t, cmd.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	out = structured(t, res)
	draft = items(t, out, "drafts")[0].(map[string]any)
	if res.IsError || out["mode"] != "draft" || draft["text"] != "Am notat." {
		t.Fatalf("command hook: %s %#v", resultText(t, res), out)
	}
}

func TestSuggestReplyEdges(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	if err := f.store.UpsertChat(ctx, store.Chat{ID: "empty", Kind: "individual", Name: "Nimeni"}); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "empty"})
	if res.IsError {
		t.Fatalf("empty: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["mode"] != "no_model" || len(items(t, contextOf(t, out), "messages")) != 0 {
		t.Fatalf("empty context: %#v", out)
	}
	draft := items(t, out, "drafts")[0].(map[string]any)
	if draft["text"] != "" || !hasMissing(t, draft, "conversation") {
		t.Fatalf("empty draft: %#v", draft)
	}
	if strings.Contains(resultText(t, res), "Am văzut") || strings.Contains(strings.ToLower(resultText(t, res)), "hello") {
		t.Fatalf("empty chat grew a greeting: %s", resultText(t, res))
	}

	mustReplyChat(t, f, "solo", "Solo")
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "solo", ID: "s1", SenderID: "me", FromMe: true, TS: testBase, Text: "Revin eu cu cifra 40.", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "solo"})
	draft = items(t, structured(t, res), "drafts")[0].(map[string]any)
	if draft["text"] != "" || !hasMissing(t, draft, "inbound") || strings.Contains(draft["text"].(string), "40") {
		t.Fatalf("no inbound: %#v", draft)
	}
	if contextOf(t, structured(t, res))["intent"] != nil && contextOf(t, structured(t, res))["intent"] != "" {
		t.Fatalf("invented intent: %#v", contextOf(t, structured(t, res)))
	}

	if err := f.store.UpsertChat(ctx, store.Chat{ID: "ghost", Kind: "individual", Name: "Ghost"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ghost", ID: "g1", SenderID: "ghost", TS: testBase, Text: "Salut din București, 你好", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ghost"})
	if res.IsError {
		t.Fatalf("missing contact: %s", resultText(t, res))
	}
	got := contextOf(t, structured(t, res))
	if got["contact_missing"] != true || got["contact_id"] != "ghost" || got["contact"] != nil {
		t.Fatalf("missing contact context: %#v", got)
	}
	msgs := items(t, got, "messages")
	if len(msgs) != 1 || msgs[0].(map[string]any)["text"] != "Salut din București, 你好" {
		t.Fatalf("missing contact messages: %#v", msgs)
	}

	if err := f.store.UpsertChat(ctx, store.Chat{ID: "long", Kind: "individual", Name: "Lung"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertContact(ctx, "long", "Lung"); err != nil {
		t.Fatal(err)
	}
	var many []store.Message
	for i := 0; i < 45; i++ {
		many = append(many, store.Message{
			ChatID: "long", ID: id2(i), SenderID: "long", TS: testBase + int64(i)*testMin,
			Text: "nota", Kind: "text",
		})
	}
	many[0].Text = "inceput"
	many[44].Text = "Cât costă?"
	if err := f.store.UpsertMessages(ctx, many); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "long"})
	got = contextOf(t, structured(t, res))
	msgs = items(t, got, "messages")
	if got["truncated"] != true || len(msgs) != 20 {
		t.Fatalf("long thread: %d truncated=%v", len(msgs), got["truncated"])
	}
	if msgs[0].(map[string]any)["text"] == "inceput" || msgs[len(msgs)-1].(map[string]any)["text"] != "Cât costă?" {
		t.Fatalf("window: first %#v last %#v", msgs[0], msgs[len(msgs)-1])
	}
	if got["intent"] != "price_question" {
		t.Fatalf("long intent: %#v", got["intent"])
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "long", "limit": 100})
	if len(items(t, contextOf(t, structured(t, res)), "messages")) != 40 {
		t.Fatalf("limit clamp: %d", len(items(t, contextOf(t, structured(t, res)), "messages")))
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "long", "message_id": id2(0)})
	got = contextOf(t, structured(t, res))
	msgs = items(t, got, "messages")
	if got["target_message_id"] != id2(0) || len(msgs) != 1 || msgs[0].(map[string]any)["text"] != "inceput" {
		t.Fatalf("old message window: %#v", got)
	}
	if number(t, got, "newer_count") != 44 || got["truncated"] != true {
		t.Fatalf("newer count: %#v", got)
	}

	if err := f.store.UpsertContact(ctx, "ana", "Ana Pop"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertContact(ctx, "mihai", "Mihai Ionescu"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.SetContactNote(ctx, "ana", "nu e vorba de ana"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.SetContactNote(ctx, "mihai", "doar grup"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "grp", Kind: "group", Name: "Transport"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "grp", ID: "a1", SenderID: "ana", TS: testBase, Text: "Eu sunt Ana", Kind: "text"},
		{ChatID: "grp", ID: "m1", SenderID: "mihai", TS: testBase + testMin, Text: "Cât costă?", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "grp"})
	got = contextOf(t, structured(t, res))
	contact := got["contact"].(map[string]any)
	if contact["id"] != "mihai" || contact["note"] != "doar grup" {
		t.Fatalf("group profile: %#v", contact)
	}
	if strings.Contains(resultText(t, res), "nu e vorba de ana") {
		t.Fatalf("group used the other person: %s", resultText(t, res))
	}

	seedReplyChat(t, f)
	res = call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana", "message_id": "p1"})
	got = contextOf(t, structured(t, res))
	if got["target_message_id"] != "p1" || got["intent"] != "price_question" {
		t.Fatalf("selected message: %#v", got)
	}
	draft = items(t, structured(t, res), "drafts")[0].(map[string]any)
	if draft["text"] != "Am văzut." {
		t.Fatalf("draft followed the latest price instead of the selected message: %#v", draft)
	}
	if len(items(t, got, "messages")) != 4 {
		t.Fatalf("selected message dropped the later thread: %#v", got["messages"])
	}

	missing := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "nope"})
	if !missing.IsError || !strings.Contains(resultText(t, missing), "not found") {
		t.Fatalf("missing chat: %s", resultText(t, missing))
	}
	badMsg := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana", "message_id": "nope"})
	if !badMsg.IsError || !strings.Contains(resultText(t, badMsg), "message_id") {
		t.Fatalf("missing message: %s", resultText(t, badMsg))
	}
	blank := call(t, f.session, "suggest_reply", map[string]any{"chat_id": " "})
	if !blank.IsError || !strings.Contains(resultText(t, blank), "chat_id is required") {
		t.Fatalf("blank: %s", resultText(t, blank))
	}
}

func TestSuggestReplyDoesNotSend(t *testing.T) {
	live := &fakeLive{ready: true, id: "sent"}
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: live, ReplyGenerator: &fakeReplyGenerator{text: "Transportul e 150 lei."}})
	seedReplyChat(t, f)
	ctx := context.Background()
	before, err := f.store.Messages(ctx, store.MessageRange{ChatID: "ioana", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "ioana"})
	if res.IsError {
		t.Fatalf("suggest_reply: %s", resultText(t, res))
	}
	if structured(t, res)["sent"] != false {
		t.Fatal("sent was true")
	}
	if live.text != "" || live.chatID != "" || live.readCalls != 0 {
		t.Fatalf("suggest_reply touched live: %#v", live)
	}
	after, err := f.store.Messages(ctx, store.MessageRange{ChatID: "ioana", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("message count %d, was %d", len(after), len(before))
	}
}

type fakeReplyGenerator struct {
	text string
	err  error
	got  []byte
}

func (f *fakeReplyGenerator) Draft(_ context.Context, brief []byte) (string, error) {
	f.got = append([]byte(nil), brief...)
	return f.text, f.err
}

func seedReplyChat(t *testing.T, f *fixture) {
	t.Helper()
	ctx := context.Background()
	mustReplyChat(t, f, "ioana", "Ioana Pop")
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ioana", ID: "p1", SenderID: "ioana", TS: testBase, Text: "Bună", Kind: "text"},
		{ChatID: "ioana", ID: "p2", SenderID: "me", FromMe: true, TS: testBase + testMin, Text: "Salut", Kind: "text"},
		{ChatID: "ioana", ID: "p2b", SenderID: "ioana", TS: testBase + 2*testMin, Text: "谢谢", Kind: "text"},
		{ChatID: "ioana", ID: "p3", SenderID: "ioana", TS: testBase + 3*testMin, Text: "你好, Cât costă transportul?", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetContactTag(ctx, "ioana", "rescue"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.SetContactNote(ctx, "ioana", "preferă Cluj"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.UpsertContactFact(ctx, store.FactInput{ContactID: "ioana", Kind: "detail", Text: "transport 150 lei"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.UpsertContactFact(ctx, store.FactInput{ContactID: "ioana", Kind: "next_step", Text: "sună înapoi"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "side", Kind: "individual", Name: "Side"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "side", ID: "side1", SenderID: "side", TS: testBase, Text: "cod-secret-plecam", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
}

func mustReplyChat(t *testing.T, f *fixture, id, name string) {
	t.Helper()
	ctx := context.Background()
	if err := f.store.UpsertContact(ctx, id, name); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: id, Kind: "individual", Name: name}); err != nil {
		t.Fatal(err)
	}
}

func contextOf(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	ctx, ok := out["context"].(map[string]any)
	if !ok {
		t.Fatalf("context is %T", out["context"])
	}
	return ctx
}

func factText(t *testing.T, contact map[string]any, key, text string) bool {
	t.Helper()
	for _, item := range items(t, contact, key) {
		if item.(map[string]any)["text"] == text {
			return true
		}
	}
	return false
}

func hasMissing(t *testing.T, draft map[string]any, want string) bool {
	t.Helper()
	for _, item := range items(t, draft, "missing") {
		if item == want {
			return true
		}
	}
	return false
}

func id2(n int) string {
	if n < 10 {
		return "m0" + string(rune('0'+n))
	}
	return "m" + string(rune('0'+n/10)) + string(rune('0'+n%10))
}

func TestSuggestReplyTemplateLanguage(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"english", "How much is the bike?", "I don't have the price noted."},
		{"french letters are not romanian", "Où êtes-vous? How much, s'il vous plaît?", "I don't have the price noted."},
		{"romanian with diacritics", "Cât costă bicicleta?", "Nu am prețul notat."},
		{"romanian without diacritics", "Buna, cat costa bicicleta?", "Nu am prețul notat."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			mustReplyChat(t, f, "nora", "Nora Field")
			if err := f.store.UpsertMessages(context.Background(), []store.Message{
				{ChatID: "nora", ID: "q", SenderID: "nora", TS: testBase, Text: tc.text, Kind: "text"},
			}); err != nil {
				t.Fatal(err)
			}
			res := call(t, f.session, "suggest_reply", map[string]any{"chat_id": "nora"})
			draft := items(t, structured(t, res), "drafts")[0].(map[string]any)
			if draft["text"] != tc.want {
				t.Fatalf("got %q, want %q", draft["text"], tc.want)
			}
		})
	}
}
