package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

type fixture struct {
	session *mcp.ClientSession
	store   *store.Store
	path    string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWithOptions(t, Options{})
}

func newFixtureWithOptions(t *testing.T, opts Options) *fixture {
	t.Helper()
	return newFixtureWithClientOptions(t, opts, nil, nil)
}

func newFixtureWithClientOptions(t *testing.T, opts Options, clientOpts *mcp.ClientOptions, sessionOpts *mcp.ClientSessionOptions) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "archive.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	opts.Version = "test"
	opts.DBPath = path
	if opts.Location == nil {
		opts.Location = time.UTC
	}
	srv := New(st, opts)
	t1, t2 := mcp.NewInMemoryTransports()
	ctx := context.Background()
	serverSession, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, clientOpts)
	session, err := client.Connect(ctx, t2, sessionOpts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	return &fixture{session: session, store: st, path: path}
}

var (
	testBase = time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC).UnixMilli()
	testMin  = int64(time.Minute.Milliseconds())
)

func (f *fixture) seed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.store.UpsertContact(ctx, "ana", "Ana Pop"))
	must(f.store.UpsertContact(ctx, "mihai", "Mihai Ionescu"))
	must(f.store.UpsertContact(ctx, "300", "Andrei Pop"))
	must(f.store.UpsertChat(ctx, store.Chat{ID: "ana", Kind: "individual", Encrypted: true, LastActivity: testBase + 15*testMin, LastRead: testBase}))
	must(f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "m1", SenderID: "ana", TS: testBase + 5*testMin, Text: "Bună, ai trimis factura?", Kind: "text"},
		{ChatID: "ana", ID: "m2", SenderID: "me", FromMe: true, TS: testBase + 10*testMin, Text: "Da, acum trimit.", Kind: "text"},
		{ChatID: "ana", ID: "m3", SenderID: "ana", TS: testBase + 15*testMin, Text: "Mulțumesc!", Kind: "text"},
	}))
	must(f.store.UpsertChat(ctx, store.Chat{ID: "200", Kind: "group", Name: "Transport", LastActivity: testBase + 9*testMin}))
	must(f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "200", ID: "g1", SenderID: "mihai", TS: testBase + 8*testMin, Text: "Plecăm la 8.", Kind: "text"},
		{ChatID: "200", ID: "g2", SenderID: "ana", TS: testBase + 9*testMin, Text: "Ok", Kind: "text"},
	}))
	must(f.store.UpsertChat(ctx, store.Chat{ID: "300", Kind: "individual", LastActivity: testBase - 60*testMin, LastRead: testBase - 60*testMin}))
	must(f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "300", ID: "r1", SenderID: "300", TS: testBase - 60*testMin, Text: "mesaj citit", Kind: "text"},
	}))
}

func call(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("tool result has no content")
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("tool result content is %T, want text", res.Content[0])
	}
	return text.Text
}

func structured(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	// The SDK decodes numbers as json.Number. Decode again to compare them as
	// plain float64 values.
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err = json.Unmarshal(raw, &m); err != nil || m == nil {
		t.Fatalf("structured content is %T, want object", res.StructuredContent)
	}
	return m
}

func number(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	n, ok := m[key].(float64)
	if !ok {
		t.Fatalf("%s is %T, want number", key, m[key])
	}
	return n
}

func items(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	list, ok := m[key].([]any)
	if !ok {
		t.Fatalf("%s is %T, want array", key, m[key])
	}
	return list
}

var localWriteTools = map[string]bool{
	"mark_read":             true,
	"send_message":          true,
	"save_reply_draft":      true,
	"link_chat":             true,
	"set_chat_label":        true,
	"remove_chat_label":     true,
	"set_contact_tag":       true,
	"remove_contact_tag":    true,
	"set_contact_note":      true,
	"upsert_contact_fact":   true,
	"propose_contact_facts": true,
	"accept_fact_proposal":  true,
	"reject_fact_proposal":  true,
	"resolve_next_step":     true,
	"suggest_contact_tags":  true,
	"triage_inbox":          true,
	"accept_tag_suggestion": true,
	"reject_tag_suggestion": true,
}

func TestToolCatalogAndInstructions(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var tools []*mcp.Tool
	for tool, err := range f.session.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		tools = append(tools, tool)
	}
	want := []string{
		"catch_up", "unread_digest", "list_chats", "list_group_members", "get_group_info", "set_chat_label", "remove_chat_label",
		"set_contact_tag", "remove_contact_tag", "set_contact_note", "get_contact", "list_contacts_by_tag",
		"upsert_contact_fact", "resolve_next_step", "list_open_next_steps",
		"suggest_contact_tags", "triage_inbox", "list_tag_suggestions", "accept_tag_suggestion", "reject_tag_suggestion",
		"feed", "work_inbox", "summarize_chat", "suggest_reply", "save_reply_draft", "list_reply_drafts", "link_chat", "read_messages", "get_message", "get_attachment", "get_media",
		"propose_contact_facts", "list_fact_proposals", "accept_fact_proposal", "reject_fact_proposal",
		"search", "search_by_image", "search_messages", "semantic_search", "find_contacts", "find_contact", "archive_overview", "get_status", "mark_read",
	}
	if len(tools) != len(want) {
		t.Fatalf("got %d tools, want %d", len(tools), len(want))
	}
	seen := map[string]bool{}
	for _, tool := range tools {
		seen[tool.Name] = true
		if tool.Description == "" || tool.Title == "" {
			t.Fatalf("%s has no description or title", tool.Name)
		}
		schema, ok := tool.InputSchema.(map[string]any)
		if !ok || schema["type"] != "object" {
			t.Fatalf("%s input schema is %#v", tool.Name, tool.InputSchema)
		}
		if schema["additionalProperties"] != false {
			t.Fatalf("%s accepts unknown parameters: %#v", tool.Name, schema)
		}
		readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		writes := localWriteTools[tool.Name]
		if writes && readOnly {
			t.Fatalf("%s is marked read-only", tool.Name)
		}
		if !writes && !readOnly {
			t.Fatalf("%s is not marked read-only", tool.Name)
		}
	}
	for _, name := range want {
		if !seen[name] {
			t.Fatalf("tool %s is missing", name)
		}
	}

	init := f.session.InitializeResult()
	if init.ServerInfo.Name != "mezzenger" {
		t.Fatalf("server name: %q", init.ServerInfo.Name)
	}
	for _, word := range []string{"catch_up", "read_messages", "mark_read", "live session"} {
		if !strings.Contains(init.Instructions, word) {
			t.Fatalf("instructions do not mention %q: %s", word, init.Instructions)
		}
	}
	if strings.Contains(init.Instructions, "send_message") {
		t.Fatalf("instructions advertise send_message without opt-in: %s", init.Instructions)
	}
}

func TestCatchUp(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "catch_up", map[string]any{})
	if res.IsError {
		t.Fatalf("catch_up failed: %s", resultText(t, res))
	}
	text := resultText(t, res)
	for _, want := range []string{
		"2 unread chats", "4 messages waiting", "Ana Pop", "Transport",
		"awaiting reply", "Mulțumesc!", "Ok", "unread=2",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("catch_up text does not contain %q:\n%s", want, text)
		}
	}
	out := structured(t, res)
	if number(t, out, "unread_chats") != 2 || number(t, out, "unread_messages") != 4 {
		t.Fatalf("totals: %#v", out)
	}
	chats := items(t, out, "chats")
	if len(chats) != 2 {
		t.Fatalf("chats: %d", len(chats))
	}
	first := chats[0].(map[string]any)
	if first["chat_id"] != "ana" || first["awaiting_reply"] != true || number(t, first, "unread") != 2 {
		t.Fatalf("first chat: %#v", first)
	}
	latest := first["latest"].(map[string]any)
	if latest["sender_name"] != "Ana Pop" || latest["text"] != "Mulțumesc!" {
		t.Fatalf("latest: %#v", latest)
	}
}

func TestFeed(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "feed", map[string]any{"limit": 3})
	if res.IsError {
		t.Fatalf("feed: %s", resultText(t, res))
	}
	out := structured(t, res)
	msgs := items(t, out, "messages")
	if len(msgs) != 3 {
		t.Fatalf("window: %#v", msgs)
	}
	// Newest three of the seed, oldest of that window first: g2, m2, m3.
	if msgs[0].(map[string]any)["message_id"] != "g2" || msgs[2].(map[string]any)["message_id"] != "m3" {
		t.Fatalf("arrival order: %#v", msgs)
	}
	if msgs[2].(map[string]any)["sender_name"] != "Ana Pop" || msgs[2].(map[string]any)["text"] != "Mulțumesc!" {
		t.Fatalf("sender or text: %#v", msgs[2])
	}
	cursor, _ := out["next_cursor"].(string)
	if cursor == "" {
		t.Fatal("missing next_cursor")
	}

	again := call(t, f.session, "feed", map[string]any{"cursor": cursor})
	if again.IsError {
		t.Fatalf("feed cursor: %s", resultText(t, again))
	}
	if !strings.Contains(resultText(t, again), "No new messages in the local archive.") {
		t.Fatalf("idle poll: %s", resultText(t, again))
	}
	idle := structured(t, again)
	if idle["next_cursor"] != cursor || len(items(t, idle, "messages")) != 0 {
		t.Fatalf("idle cursor: %#v", idle)
	}

	ctx := context.Background()
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "m4", SenderID: "ana", TS: testBase + 20*testMin, Text: "E pe drum.", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	fresh := call(t, f.session, "feed", map[string]any{"cursor": cursor})
	if fresh.IsError {
		t.Fatalf("incremental feed: %s", resultText(t, fresh))
	}
	got := items(t, structured(t, fresh), "messages")
	if len(got) != 1 || got[0].(map[string]any)["message_id"] != "m4" || got[0].(map[string]any)["chat_id"] != "ana" {
		t.Fatalf("new message: %#v", got)
	}
	if got[0].(map[string]any)["text"] != "E pe drum." {
		t.Fatalf("text: %#v", got[0])
	}

	none := call(t, f.session, "feed", map[string]any{"intent": "adoption_request"})
	if none.IsError || !strings.Contains(resultText(t, none), "No messages with intent adoption_request") {
		t.Fatalf("empty intent feed: %s", resultText(t, none))
	}

	bad := call(t, f.session, "feed", map[string]any{"cursor": "nope"})
	if !bad.IsError || !strings.Contains(resultText(t, bad), "invalid cursor") {
		t.Fatalf("bad cursor: %s", resultText(t, bad))
	}
}

type fakeSummarizer struct {
	text string
	err  error
	got  []byte
}

func (f *fakeSummarizer) Summarize(_ context.Context, extract []byte) (string, error) {
	f.got = append([]byte(nil), extract...)
	return f.text, f.err
}

func TestSummarizeChat(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "summarize_chat", map[string]any{"chat_id": "ana", "limit": 2})
	if res.IsError {
		t.Fatalf("summarize_chat: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["mode"] != "extract" || out["summary"] != nil {
		t.Fatalf("unconfigured hook: %#v", out)
	}
	if number(t, out, "message_count") != 3 || number(t, out, "from_me") != 1 || number(t, out, "from_others") != 2 {
		t.Fatalf("counts: %#v", out)
	}
	parts := items(t, out, "participants")
	if len(parts) != 2 || parts[0].(map[string]any)["id"] != "ana" || number(t, parts[0].(map[string]any), "messages") != 2 {
		t.Fatalf("participants: %#v", parts)
	}
	msgs := items(t, out, "messages")
	if len(msgs) != 2 || msgs[0].(map[string]any)["id"] != "m2" || msgs[1].(map[string]any)["id"] != "m3" {
		t.Fatalf("recent: %#v", msgs)
	}
	if !strings.Contains(resultText(t, res), "No summarize hook is configured") {
		t.Fatalf("extract text: %s", resultText(t, res))
	}
	if number(t, out, "unread") != 2 {
		t.Fatalf("unread: %#v", out)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "price_question 1") || !strings.Contains(text, "other 2") || !strings.Contains(text, "last message:") {
		t.Fatalf("summary text:\n%s", text)
	}

	since := time.UnixMilli(testBase + 6*testMin).UTC().Format(time.RFC3339)
	res = call(t, f.session, "summarize_chat", map[string]any{"chat_id": "ana", "since": since})
	out = structured(t, res)
	if number(t, out, "message_count") != 2 {
		t.Fatalf("since window: %#v", out)
	}

	missing := call(t, f.session, "summarize_chat", map[string]any{"chat_id": "nope"})
	if !missing.IsError || !strings.Contains(resultText(t, missing), "not found") {
		t.Fatalf("missing chat: %s", resultText(t, missing))
	}
}

func TestSummarizeChatDays(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "ana", Kind: "individual", Name: "Ana"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "old", SenderID: "ana", TS: now.AddDate(0, 0, -10).UnixMilli(), Text: "old", Kind: "text"},
		{ChatID: "ana", ID: "new", SenderID: "ana", TS: now.Add(-time.Hour).UnixMilli(), Text: "new", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "summarize_chat", map[string]any{"chat_id": "ana", "days": 1})
	if res.IsError {
		t.Fatalf("days=1: %s", resultText(t, res))
	}
	out := structured(t, res)
	if number(t, out, "message_count") != 1 {
		t.Fatalf("last day: %#v", out)
	}
	msgs := items(t, out, "messages")
	if len(msgs) != 1 || msgs[0].(map[string]any)["id"] != "new" {
		t.Fatalf("last day messages: %#v", msgs)
	}
	res = call(t, f.session, "summarize_chat", map[string]any{"chat_id": "ana", "days": 30})
	if number(t, structured(t, res), "message_count") != 2 {
		t.Fatalf("last 30 days: %#v", structured(t, res))
	}
	res = call(t, f.session, "summarize_chat", map[string]any{"chat_id": "ana", "days": 4000})
	if !res.IsError || !strings.Contains(resultText(t, res), "3650") {
		t.Fatalf("days cap: %s", resultText(t, res))
	}
}

func TestSummarizeChatHook(t *testing.T) {
	hook := &fakeSummarizer{text: "Ana asked about the invoice."}
	f := newFixtureWithOptions(t, Options{Summarizer: hook})
	f.seed(t)
	res := call(t, f.session, "summarize_chat", map[string]any{"chat_id": "ana"})
	if res.IsError {
		t.Fatalf("summarize_chat: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["mode"] != "summary" || out["summary"] != hook.text {
		t.Fatalf("hook output: %#v", out)
	}
	if !strings.Contains(string(hook.got), `"chat_id":"ana"`) || !strings.Contains(string(hook.got), `"message_count":3`) {
		t.Fatalf("hook stdin: %s", hook.got)
	}
	if !strings.Contains(resultText(t, res), hook.text) {
		t.Fatalf("prose missing from text: %s", resultText(t, res))
	}

	failing := newFixtureWithOptions(t, Options{Summarizer: &fakeSummarizer{err: errors.New("hook down")}})
	failing.seed(t)
	res = call(t, failing.session, "summarize_chat", map[string]any{"chat_id": "ana"})
	if res.IsError {
		t.Fatalf("failed hook should still return the extract: %s", resultText(t, res))
	}
	out = structured(t, res)
	if out["mode"] != "extract" || !strings.Contains(out["summary_error"].(string), "hook down") {
		t.Fatalf("hook error: %#v", out)
	}
	if number(t, out, "message_count") != 3 {
		t.Fatalf("extract lost after hook failure: %#v", out)
	}

	script := filepath.Join(t.TempDir(), "sum.sh")
	body := "#!/bin/sh\necho 'from the command'\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := newFixtureWithOptions(t, Options{Summarizer: commandSummarizer{command: script}})
	cmd.seed(t)
	res = call(t, cmd.session, "summarize_chat", map[string]any{"chat_id": "ana"})
	out = structured(t, res)
	if res.IsError || out["summary"] != "from the command" || out["mode"] != "summary" {
		t.Fatalf("command hook: %s %#v", resultText(t, res), out)
	}
}

func TestCatchUpEmptyArchive(t *testing.T) {
	f := newFixture(t)
	res := call(t, f.session, "catch_up", map[string]any{})
	text := resultText(t, res)
	if res.IsError || !strings.Contains(text, "No unread conversations") {
		t.Fatalf("catch_up on an empty archive: %q", text)
	}
	out := structured(t, res)
	if number(t, out, "unread_chats") != 0 || len(items(t, out, "chats")) != 0 {
		t.Fatalf("unexpected data: %#v", out)
	}
}

func TestListChatsPaging(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	first := call(t, f.session, "list_chats", map[string]any{"limit": 2})
	if first.IsError {
		t.Fatalf("list_chats: %s", resultText(t, first))
	}
	out := structured(t, first)
	chats := items(t, out, "chats")
	if len(chats) != 2 || chats[0].(map[string]any)["chat_id"] != "ana" || chats[1].(map[string]any)["chat_id"] != "200" {
		t.Fatalf("first page: %#v", chats)
	}
	cursor, _ := out["next_cursor"].(string)
	if cursor == "" {
		t.Fatal("no cursor for the next page")
	}

	second := call(t, f.session, "list_chats", map[string]any{"limit": 2, "cursor": cursor})
	out = structured(t, second)
	chats = items(t, out, "chats")
	if len(chats) != 1 || chats[0].(map[string]any)["chat_id"] != "300" {
		t.Fatalf("second page: %#v", chats)
	}
	if _, ok := out["next_cursor"]; ok {
		t.Fatalf("cursor on the last page: %#v", out)
	}
}

func TestReadMessagesPaging(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	first := call(t, f.session, "read_messages", map[string]any{"chat_id": "ana", "limit": 2})
	if first.IsError {
		t.Fatalf("read_messages: %s", resultText(t, first))
	}
	text := resultText(t, first)
	if !strings.Contains(text, "Da, acum trimit.") || !strings.Contains(text, "Mulțumesc!") {
		t.Fatalf("newest page is wrong:\n%s", text)
	}
	if strings.Contains(text, "factura") {
		t.Fatalf("the newest page leaked an older message:\n%s", text)
	}
	out := structured(t, first)
	if out["has_older"] != true {
		t.Fatalf("has_older: %#v", out)
	}
	cursor, _ := out["next_cursor"].(string)
	if cursor == "" {
		t.Fatal("no cursor")
	}

	second := call(t, f.session, "read_messages", map[string]any{"chat_id": "ana", "limit": 2, "cursor": cursor})
	text = resultText(t, second)
	if !strings.Contains(text, "factura") || strings.Contains(text, "Mulțumesc!") {
		t.Fatalf("older page is wrong:\n%s", text)
	}
	out = structured(t, second)
	if out["has_older"] != false {
		t.Fatalf("has_older on the last page: %#v", out)
	}
}

func TestReadMessagesUnreadOnly(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "ana", "unread_only": true})
	if res.IsError {
		t.Fatalf("read_messages: %s", resultText(t, res))
	}
	out := structured(t, res)
	msgs := items(t, out, "messages")
	if len(msgs) != 3 {
		t.Fatalf("messages after last read: %d", len(msgs))
	}
	text := resultText(t, res)
	if !strings.Contains(text, "unread only") || !strings.Contains(text, "You: Da, acum trimit.") {
		t.Fatalf("unread view:\n%s", text)
	}
}

func TestReadMessagesUnknownChat(t *testing.T) {
	f := newFixture(t)
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "nope"})
	if !res.IsError {
		t.Fatal("a missing chat did not produce an error result")
	}
	text := resultText(t, res)
	if !strings.Contains(text, "not found") || !strings.Contains(text, "find_contacts") {
		t.Fatalf("unhelpful error: %s", text)
	}
}

func TestSearchMessages(t *testing.T) {
	f := newFixture(t)
	f.seed(t)

	res := call(t, f.session, "search_messages", map[string]any{"query": "factura"})
	text := resultText(t, res)
	if !strings.Contains(text, "Ana Pop") || !strings.Contains(text, "Bună, ai trimis factura?") {
		t.Fatalf("search result:\n%s", text)
	}
	out := structured(t, res)
	matches := items(t, out, "matches")
	if len(matches) != 1 || matches[0].(map[string]any)["chat_id"] != "ana" {
		t.Fatalf("matches: %#v", matches)
	}

	res = call(t, f.session, "search_messages", map[string]any{"query": "mulțumesc"})
	if !strings.Contains(resultText(t, res), "Mulțumesc!") {
		t.Fatalf("diacritics were not folded: %s", resultText(t, res))
	}

	res = call(t, f.session, "search_messages", map[string]any{"query": "plecam", "chat_id": "200"})
	if !strings.Contains(resultText(t, res), "Mihai Ionescu") || !strings.Contains(resultText(t, res), "Plecăm la 8.") {
		t.Fatalf("chat filter or sender name: %s", resultText(t, res))
	}
	res = call(t, f.session, "search_messages", map[string]any{"query": "plecam", "chat_id": "ana"})
	if !strings.Contains(resultText(t, res), "No matches") {
		t.Fatalf("filter leaked a match: %s", resultText(t, res))
	}

	since := time.UnixMilli(testBase + 6*testMin).UTC().Format(time.RFC3339)
	res = call(t, f.session, "search_messages", map[string]any{"query": "factura", "since": since})
	if !strings.Contains(resultText(t, res), "No matches") {
		t.Fatalf("since was ignored: %s", resultText(t, res))
	}
	until := time.UnixMilli(testBase + 6*testMin).UTC().Format(time.RFC3339)
	res = call(t, f.session, "search_messages", map[string]any{"query": "factura", "until": until})
	if !strings.Contains(resultText(t, res), "Bună") {
		t.Fatalf("until excluded the message: %s", resultText(t, res))
	}
}

type brokenEmbedder struct{}

func (brokenEmbedder) Name() string { return "broken" }
func (brokenEmbedder) Dims() int    { return 4 }
func (brokenEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	return nil, errors.New("embedder down")
}

func TestSemanticSearch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "a", Kind: "individual", Name: "Ana Pop"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "b", Kind: "individual", Name: "Ion"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "a", ID: "adopt", SenderID: "ana", TS: testBase, Text: "I want to adopt the puppy this week", Kind: "text"},
		{ChatID: "b", ID: "invoice", SenderID: "ion", TS: testBase + testMin, Text: "the invoice for the transport is attached", Kind: "text"},
		{ChatID: "a", ID: "again", SenderID: "ana", TS: testBase + 2*testMin, Text: "can I adopt that puppy", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "semantic_search", map[string]any{"query": "adopt the puppy"})
	if res.IsError {
		t.Fatalf("semantic_search: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["backend"] != "embeddings" || out["model"] != "local-hash-v1:64" {
		t.Fatalf("backend: %#v", out)
	}
	if number(t, out, "pending") != 0 || number(t, out, "indexed") != 3 {
		t.Fatalf("index progress: %#v", out)
	}
	matches := items(t, out, "matches")
	if len(matches) == 0 {
		t.Fatal("no semantic matches")
	}
	top := matches[0].(map[string]any)
	msg := top["message"].(map[string]any)
	if msg["id"] == "invoice" || top["chat_id"] == "b" {
		t.Fatalf("invoice ranked first: %#v", matches)
	}
	if top["score"] == nil || number(t, top, "score") <= 0 {
		t.Fatalf("score: %#v", top)
	}

	res = call(t, f.session, "semantic_search", map[string]any{"query": "adopt the puppy", "chat_id": "b"})
	if len(items(t, structured(t, res), "matches")) != 0 {
		t.Fatalf("chat filter leaked: %#v", structured(t, res))
	}
}

func lexicalBackend(f *fixture) string {
	if f.store.UsesFTS() {
		return "fts5"
	}
	return "folded"
}

func TestSemanticSearchFallsBack(t *testing.T) {
	off := newFixtureWithOptions(t, Options{EmbeddingsDisabled: true})
	off.seed(t)
	res := call(t, off.session, "semantic_search", map[string]any{"query": "factura"})
	if res.IsError {
		t.Fatalf("disabled embeddings: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["backend"] != lexicalBackend(off) || !strings.Contains(out["fallback"].(string), "disabled") {
		t.Fatalf("fallback: %#v", out)
	}
	if !strings.Contains(resultText(t, res), "Bună, ai trimis factura?") {
		t.Fatalf("lexical text: %s", resultText(t, res))
	}

	broken := newFixtureWithOptions(t, Options{Embedder: brokenEmbedder{}})
	broken.seed(t)
	res = call(t, broken.session, "semantic_search", map[string]any{"query": "factura"})
	if res.IsError {
		t.Fatalf("broken embedder should fall back: %s", resultText(t, res))
	}
	out = structured(t, res)
	if out["backend"] != lexicalBackend(broken) || !strings.Contains(out["fallback"].(string), "embedder down") {
		t.Fatalf("error fallback: %#v", out)
	}
	matches := items(t, out, "matches")
	if len(matches) != 1 || matches[0].(map[string]any)["chat_id"] != "ana" {
		t.Fatalf("lexical matches: %#v", matches)
	}
}

func TestFindContacts(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "find_contacts", map[string]any{"name": "zsofia"})
	if !strings.Contains(resultText(t, res), "No contacts") {
		t.Fatalf("unknown name: %s", resultText(t, res))
	}

	res = call(t, f.session, "find_contacts", map[string]any{"name": "ana"})
	if res.IsError {
		t.Fatalf("find_contacts: %s", resultText(t, res))
	}
	out := structured(t, res)
	matches := items(t, out, "matches")
	if len(matches) != 1 {
		t.Fatalf("matches: %#v", matches)
	}
	got := matches[0].(map[string]any)
	if got["contact_id"] != "ana" || got["chat_id"] != "ana" || got["kind"] != "contact" {
		t.Fatalf("contact: %#v", got)
	}

	res = call(t, f.session, "find_contacts", map[string]any{"name": "transport"})
	matches = items(t, structured(t, res), "matches")
	if len(matches) != 1 || matches[0].(map[string]any)["kind"] != "group" {
		t.Fatalf("group: %#v", matches)
	}
}

func TestGetMessageReturnsFullText(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	long := strings.Repeat("șir lung ", 300) // 2700 runes, over the list limit
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "42", Kind: "individual", LastActivity: testBase + testMin}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "42", ID: "long", SenderID: "42", TS: testBase + testMin, Text: long, Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "42"})
	text := resultText(t, res)
	if !strings.Contains(text, "get_message chat_id=42 message_id=long") {
		t.Fatalf("no pointer to the full text:\n%s", text)
	}

	res = call(t, f.session, "get_message", map[string]any{"chat_id": "42", "message_id": "long"})
	if res.IsError {
		t.Fatalf("get_message: %s", resultText(t, res))
	}
	out := structured(t, res)
	msg := out["message"].(map[string]any)
	if msg["text"] != long {
		t.Fatalf("full text has %d runes, want %d", len([]rune(msg["text"].(string))), len([]rune(long)))
	}
	if _, ok := msg["truncated"]; ok {
		t.Fatalf("full message marked truncated: %#v", msg)
	}
}

func TestArchiveOverview(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("archive_overview: %s", resultText(t, res))
	}
	out := structured(t, res)
	if number(t, out, "chats") != 3 || number(t, out, "messages") != 6 || number(t, out, "contacts") != 3 {
		t.Fatalf("counts: %#v", out)
	}
	if number(t, out, "unread_chats") != 2 || number(t, out, "unread_messages") != 4 {
		t.Fatalf("unread: %#v", out)
	}
	if out["database_path"] != f.path {
		t.Fatalf("path: %#v", out["database_path"])
	}
	text := resultText(t, res)
	if !strings.Contains(text, f.path) || !strings.Contains(text, "range:") || !strings.Contains(text, "last message:") || !strings.Contains(text, "live: not configured") {
		t.Fatalf("overview text:\n%s", text)
	}
	age, _ := out["newest_age"].(string)
	if age == "" || !strings.Contains(text, "last message: "+age) {
		t.Fatalf("newest age %q missing from:\n%s", age, text)
	}
	if out["live_connected"] != false || out["live_expired"] != false {
		t.Fatalf("live flags: %#v", out)
	}
	if _, ok := out["live_since"]; ok {
		t.Fatalf("live_since set without a session: %#v", out["live_since"])
	}

	empty := newFixture(t)
	res = call(t, empty.session, "archive_overview", map[string]any{})
	if !strings.Contains(resultText(t, res), "empty:") {
		t.Fatalf("empty archive overview:\n%s", resultText(t, res))
	}
}

func TestMarkRead(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "mark_read", map[string]any{"chat_id": "ana"})
	if res.IsError {
		t.Fatalf("mark_read: %s", resultText(t, res))
	}
	out := structured(t, res)
	if number(t, out, "unread") != 0 {
		t.Fatalf("unread after mark: %#v", out)
	}
	if !strings.Contains(resultText(t, res), "Unread messages: 0.") {
		t.Fatalf("mark_read text: %s", resultText(t, res))
	}

	// A future time must not hide messages that arrive later.
	res = call(t, f.session, "mark_read", map[string]any{"chat_id": "200", "up_to": "2099-01-01T00:00:00Z"})
	if res.IsError {
		t.Fatalf("mark_read with a future date: %s", resultText(t, res))
	}
	if err := f.store.UpsertMessages(context.Background(), []store.Message{
		{ChatID: "200", ID: "g3", SenderID: "mihai", TS: testBase + 30*testMin, Text: "nou", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "catch_up", map[string]any{})
	if !strings.Contains(resultText(t, res), "Transport") {
		t.Fatalf("a message after the future mark is not unread:\n%s", resultText(t, res))
	}

	res = call(t, f.session, "mark_read", map[string]any{"chat_id": "nope"})
	if !res.IsError {
		t.Fatal("mark_read on a missing chat did not fail")
	}
}

func TestInputErrors(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"list_chats", map[string]any{"filter": "recent"}, "use all, unread, groups, or individual"},
		{"list_chats", map[string]any{"cursor": "!!!"}, "invalid cursor"},
		{"read_messages", map[string]any{"chat_id": ""}, "chat_id is required"},
		{"search_messages", map[string]any{"query": "  "}, "query is empty"},
		{"search_messages", map[string]any{"query": "x", "since": "yesterday"}, "time \"yesterday\""},
		{"find_contacts", map[string]any{"name": " "}, "name is empty"},
		{"get_message", map[string]any{"chat_id": "ana"}, "message_id"},
		{"get_message", map[string]any{"chat_id": "ana", "message_id": " "}, "message_id is required"},
	}
	for _, tc := range cases {
		res := call(t, f.session, tc.name, tc.args)
		if !res.IsError {
			t.Fatalf("%s %v did not fail", tc.name, tc.args)
		}
		if text := resultText(t, res); !strings.Contains(text, tc.want) {
			t.Fatalf("%s %v: %q does not contain %q", tc.name, tc.args, text, tc.want)
		}
	}
}

func TestParseTimeFormats(t *testing.T) {
	s := &server{loc: time.UTC}
	want := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC).UnixMilli()
	for _, value := range []string{"2026-10-20 09:00", "2026-10-20T09:00:00Z", "2026-10-20T09:00:00"} {
		ms, err := s.parseTime(value)
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if ms != want {
			t.Fatalf("%q: %d, want %d", value, ms, want)
		}
	}
}

func TestCursorRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		ts int64
		id string
	}{
		{0, "0"},
		{1700000000000, "ana"},
		{1700000000000, "id|with|pipes"},
	} {
		gotTS, gotID, err := decodeCursor(encodeCursor(tc.ts, tc.id))
		if err != nil {
			t.Fatalf("%v: %v", tc, err)
		}
		if gotTS != tc.ts || gotID != tc.id {
			t.Fatalf("round trip: %d %q", gotTS, gotID)
		}
	}
}

func TestClampInt(t *testing.T) {
	for _, tc := range []struct{ n, def, max, want int }{
		{-5, 20, 50, 20},
		{0, 20, 50, 20},
		{1, 20, 50, 1},
		{500, 20, 50, 50},
	} {
		if got := clampInt(tc.n, tc.def, tc.max); got != tc.want {
			t.Fatalf("clampInt(%d): %d, want %d", tc.n, got, tc.want)
		}
	}
}

func TestFormattingHelpers(t *testing.T) {
	f := newFixture(t)
	if got := f.when(testBase); got != "2026-10-20T09:00:00Z" {
		t.Fatalf("when: %q", got)
	}
	if got, cut := clip("abc", 10); got != "abc" || cut {
		t.Fatalf("short clip: %q %v", got, cut)
	}
	if got, cut := clip("abcdef", 3); got != "abc" || !cut {
		t.Fatalf("long clip: %q %v", got, cut)
	}
	if got := displayName("  "); got != "(unnamed)" {
		t.Fatalf("empty name: %q", got)
	}
	if got := senderLabel(messageRef{FromMe: true}); got != "You" {
		t.Fatalf("sender: %q", got)
	}
	if got := formatBytes(1536); got != "1.5 KB" {
		t.Fatalf("bytes: %q", got)
	}
}

func TestTimeParsingIsLocal(t *testing.T) {
	loc := time.FixedZone("TEST", 2*3600)
	s := &server{loc: loc}
	ms, err := s.parseTime("2026-10-20")
	if err != nil {
		t.Fatal(err)
	}
	if got := time.UnixMilli(ms).In(loc).Format(time.RFC3339); got != "2026-10-20T00:00:00+02:00" {
		t.Fatalf("local midnight: %s", got)
	}
	if _, err := s.parseTime("not a date"); err == nil {
		t.Fatal("accepted an invalid time")
	}
}

func (f *fixture) when(ms int64) string {
	return (&server{loc: time.UTC}).when(ms)
}

func TestErrorMessageMentionsValidTools(t *testing.T) {
	f := newFixture(t)
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "nope"})
	text := resultText(t, res)
	for _, want := range []string{"find_contacts", "list_chats"} {
		if !strings.Contains(text, want) {
			t.Fatalf("error does not point at %s: %s", want, text)
		}
	}
}

func TestToolResultHasStructuredContent(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "list_chats", map[string]any{})
	if res.StructuredContent == nil {
		t.Fatal("no structured content")
	}
	if !strings.Contains(resultText(t, res), "chats") {
		t.Fatalf("text half missing: %q", resultText(t, res))
	}
}

func TestCatchUpLimit(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "catch_up", map[string]any{"limit": 1})
	out := structured(t, res)
	if len(items(t, out, "chats")) != 1 || out["more"] != true {
		t.Fatalf("limit was not applied: %#v", out)
	}
}

func TestReadMessagesSince(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	since := time.UnixMilli(testBase + 12*testMin).UTC().Format(time.RFC3339)
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "ana", "since": since})
	if res.IsError {
		t.Fatalf("read_messages since: %s", resultText(t, res))
	}
	out := structured(t, res)
	msgs := items(t, out, "messages")
	if len(msgs) != 1 || msgs[0].(map[string]any)["id"] != "m3" {
		t.Fatalf("since filter: %#v", msgs)
	}
	if !strings.Contains(resultText(t, res), "since=") {
		t.Fatalf("window not shown: %s", resultText(t, res))
	}

	// unread_only with an earlier since keeps the last read point.
	res = call(t, f.session, "read_messages", map[string]any{
		"chat_id": "ana", "unread_only": true, "since": "2020-01-01",
	})
	if msgs = items(t, structured(t, res), "messages"); len(msgs) != 3 {
		t.Fatalf("since moved the unread start backwards: %#v", msgs)
	}
}

func TestPluralization(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	call(t, f.session, "mark_read", map[string]any{"chat_id": "ana"})
	text := resultText(t, call(t, f.session, "catch_up", map[string]any{}))
	if !strings.Contains(text, "1 unread chat, 2 messages waiting.") {
		t.Fatalf("catch_up pluralization: %s", text)
	}
	text = resultText(t, call(t, f.session, "list_chats", map[string]any{"limit": 1}))
	if !strings.Contains(text, "1 chat, newest first.") {
		t.Fatalf("list_chats pluralization: %s", text)
	}
	text = resultText(t, call(t, f.session, "search_messages", map[string]any{"query": "factura"}))
	if !strings.Contains(text, "1 match for") {
		t.Fatalf("search pluralization: %s", text)
	}
}

func TestReadMessagesCapsThePage(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "busy", Kind: "individual", LastActivity: testBase + 100*testMin}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 2000)
	for i := 0; i < 12; i++ {
		if err := f.store.UpsertMessages(ctx, []store.Message{{
			ChatID: "busy", ID: fmt.Sprintf("m%d", i), SenderID: "busy",
			TS: testBase + int64(i)*testMin, Text: long, Kind: "text",
		}}); err != nil {
			t.Fatal(err)
		}
	}
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "busy", "limit": 50})
	out := structured(t, res)
	msgs := items(t, out, "messages")
	if len(msgs) < 2 || len(msgs) >= 12 {
		t.Fatalf("page was not bounded: %d messages", len(msgs))
	}
	if out["has_older"] != true {
		t.Fatalf("dropped messages are not reachable: %#v", out)
	}
	last := msgs[len(msgs)-1].(map[string]any)
	if last["id"] != "m11" {
		t.Fatalf("newest message was dropped: %#v", last)
	}
	if cursor, _ := out["next_cursor"].(string); cursor == "" {
		t.Fatal("no cursor after trimming")
	}
}

func TestSearchBySender(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "search_messages", map[string]any{"query": "plecam", "sender_id": "mihai"})
	if !strings.Contains(resultText(t, res), "Plecăm") {
		t.Fatalf("sender filter lost the match: %s", resultText(t, res))
	}
	res = call(t, f.session, "search_messages", map[string]any{"query": "plecam", "sender_id": "ana"})
	if !strings.Contains(resultText(t, res), "No matches") {
		t.Fatalf("sender filter leaked a match: %s", resultText(t, res))
	}
}

func TestSearchPagesWithCursor(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, chat := range []string{"x", "y"} {
		if err := f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "individual", LastActivity: testBase, LastRead: testBase}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"a", "b", "c"} {
			if err := f.store.UpsertMessages(ctx, []store.Message{{
				ChatID: chat, ID: id, SenderID: "x", TS: testBase, Text: "raport comun", Kind: "text",
			}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var got []string
	cursor := ""
	for page := 0; page < 7; page++ {
		args := map[string]any{"query": "raport", "limit": 1}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := call(t, f.session, "search_messages", args)
		if res.IsError {
			t.Fatalf("search: %s", resultText(t, res))
		}
		out := structured(t, res)
		matches := items(t, out, "matches")
		if len(matches) != 1 {
			t.Fatalf("page %d: %d matches", page, len(matches))
		}
		hit := matches[0].(map[string]any)
		msg := hit["message"].(map[string]any)
		got = append(got, hit["chat_id"].(string)+"/"+msg["id"].(string))
		next, _ := out["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if join := strings.Join(got, " "); join != "y/c y/b y/a x/c x/b x/a" {
		t.Fatalf("search pages: %s", join)
	}
}

type fakeLive struct {
	ready     bool
	chatID    string
	text      string
	id        string
	err       error
	readChat  string
	readUntil int64
	readErr   error
	readCalls int
	sendCalls int
}

func (f *fakeLive) Ready() bool { return f.ready }

func (f *fakeLive) MarkRead(ctx context.Context, chatID string, until int64) (bool, error) {
	f.readChat = chatID
	f.readUntil = until
	f.readCalls++
	return f.readErr == nil, f.readErr
}

func (f *fakeLive) SendApproved(ctx context.Context, recipient store.ReplyRecipient, text string) (string, error) {
	f.chatID, f.text = recipient.ChatID, text
	f.sendCalls++
	if f.err != nil {
		return "", f.err
	}
	if f.id == "" {
		f.id = "out-1"
	}
	return f.id, nil
}

func draftArgs(t *testing.T, f *fixture, approved bool) map[string]any {
	t.Helper()
	ctx := context.Background()
	confirmAnaLink(t, f.store)
	draft, err := f.store.SaveReplyDraft(ctx, 0, 0, "ana", "salut")
	if err != nil {
		t.Fatal(err)
	}
	if approved {
		chat, err := f.store.Chat(ctx, "ana")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.ApproveReplyDraft(ctx, draft, chat.ReplyRecipient()); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]any{"draft_id": draft.ID, "revision": draft.Revision}
}

func TestSendMessageRequiresConfirmation(t *testing.T) {
	live := &fakeLive{ready: true}
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: live})
	f.seed(t)
	res := call(t, f.session, "send_message", draftArgs(t, f, false))
	if !res.IsError || !strings.Contains(resultText(t, res), "not confirmed") {
		t.Fatalf("unconfirmed send: %s", resultText(t, res))
	}
	if live.chatID != "" {
		t.Fatal("the live sender was called without confirmation")
	}
}

func TestSendMessageNotConnected(t *testing.T) {
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: &fakeLive{ready: false}})
	f.seed(t)
	res := call(t, f.session, "send_message", draftArgs(t, f, false))
	text := resultText(t, res)
	if !res.IsError || !strings.Contains(text, "still connecting") || !strings.Contains(text, "retry in a few seconds") {
		t.Fatalf("disconnected send: %s", text)
	}
	if strings.Contains(text, "retries in the background") {
		t.Fatalf("old wording: %s", text)
	}
}

func TestSendMessageExpiredAsksForLogin(t *testing.T) {
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: &statusLive{expired: true}})
	f.seed(t)
	res := call(t, f.session, "send_message", draftArgs(t, f, false))
	text := resultText(t, res)
	if !res.IsError || !strings.Contains(text, "live session expired") || !strings.Contains(text, "mezzenger login") {
		t.Fatalf("expired send: %s", text)
	}
	if strings.Contains(text, "retry") {
		t.Fatalf("expired session is not retried: %s", text)
	}
	res = call(t, f.session, "mark_read", map[string]any{"chat_id": "ana"})
	if res.IsError || !strings.Contains(resultText(t, res), "live session expired") {
		t.Fatalf("expired mark_read: %s", resultText(t, res))
	}
}

func TestSendMessageExpiredFileOnFollower(t *testing.T) {
	// Facebook rejected the cookies in the process that holds live.
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: &LiveSlot{}})
	f.seed(t)
	status := `{"state": "expired", "detail": "cookies rejected"}`
	if err := os.WriteFile(live.StatusPath(f.path), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "send_message", draftArgs(t, f, false))
	text := resultText(t, res)
	if !res.IsError || !strings.Contains(text, "live session expired (cookies rejected") || !strings.Contains(text, "mezzenger login") {
		t.Fatalf("expired follower send: %s", text)
	}
}

func TestSendMessageUnreadableStatus(t *testing.T) {
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: &LiveSlot{}})
	f.seed(t)
	if err := os.WriteFile(live.StatusPath(f.path), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "send_message", draftArgs(t, f, false))
	text := resultText(t, res)
	if !res.IsError || !strings.Contains(text, "live status is unknown") || !strings.Contains(text, "could not be read") {
		t.Fatalf("unreadable send: %s", text)
	}
}

func TestLiveDownTextPerState(t *testing.T) {
	self := 100
	cases := []struct {
		name string
		view liveView
		owns bool
		want []string
		not  []string
	}{
		{"expired", liveView{expired: true, label: "expired", detail: "cookies rejected"}, true,
			[]string{"live session expired (cookies rejected)", "run `mezzenger login`"}, []string{"retry"}},
		{"other process", liveView{connected: true, label: "connected", ownerPID: 4242}, false,
			[]string{"live Messenger is connected in another mezzenger process (pid 4242)", "send from that server"}, []string{"retry"}},
		{"unreadable", liveView{stale: true, label: "unreadable", detail: "live-status.json could not be read: bad"}, false,
			[]string{"live status is unknown", "could not be read"}, nil},
		{"stale", liveView{stale: true, label: "stale", detail: "pid 7 is not running", ownerPID: 7}, false,
			[]string{"no live Messenger session is running", "pid 7 is not running"}, []string{"another mezzenger process"}},
		{"connecting", liveView{label: "connecting"}, true,
			[]string{"still connecting", "retry in a few seconds"}, nil},
		{"own retry", liveView{label: "disconnected", detail: "inbox load failed", ownerPID: self}, false,
			[]string{"still connecting (inbox load failed)", "retry in a few seconds"}, []string{"another mezzenger process"}},
	}
	for _, tc := range cases {
		got := liveDownText(tc.view, tc.owns, self)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", tc.name, got, w)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: %q has %q", tc.name, got, n)
			}
		}
		if strings.Contains(got, "retries in the background") {
			t.Errorf("%s: old wording %q", tc.name, got)
		}
	}
}

func TestSendMessageReportsRecordedFailure(t *testing.T) {
	// The start failed and is being retried: the slot is empty and the
	// failure sits in live-status.json.
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: &LiveSlot{}})
	f.seed(t)
	status := `{"state": "disconnected", "detail": "inbox load failed: timeout"}`
	if err := os.WriteFile(live.StatusPath(f.path), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "send_message", draftArgs(t, f, false))
	if !res.IsError || !strings.Contains(resultText(t, res), "inbox load failed: timeout") {
		t.Fatalf("send error hides the failure: %s", resultText(t, res))
	}
	res = call(t, f.session, "mark_read", map[string]any{"chat_id": "ana"})
	if res.IsError || !strings.Contains(resultText(t, res), "inbox load failed: timeout") {
		t.Fatalf("mark_read hides the failure: %s", resultText(t, res))
	}
}

func TestSendMessageWhileConnecting(t *testing.T) {
	slot := &LiveSlot{}
	slot.SetConnecting()
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: slot})
	f.seed(t)
	start := time.Now()
	res := call(t, f.session, "send_message", draftArgs(t, f, false))
	if time.Since(start) > time.Second {
		t.Fatalf("send blocked for %s while live was connecting", time.Since(start))
	}
	if !res.IsError || !strings.Contains(resultText(t, res), "connecting") {
		t.Fatalf("connecting send: %s", resultText(t, res))
	}
	overview := call(t, f.session, "archive_overview", map[string]any{})
	if overview.IsError || !strings.Contains(resultText(t, overview), "live: connecting") {
		t.Fatalf("overview while connecting: %s", resultText(t, overview))
	}
	marked := call(t, f.session, "mark_read", map[string]any{"chat_id": "ana"})
	if marked.IsError || !strings.Contains(resultText(t, marked), "still connecting") {
		t.Fatalf("mark_read while connecting: %s", resultText(t, marked))
	}
}

func TestSendMessage(t *testing.T) {
	live := &fakeLive{ready: true, id: "out-42"}
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: live})
	f.seed(t)
	args := draftArgs(t, f, true)
	res := call(t, f.session, "send_message", args)
	if res.IsError {
		t.Fatalf("send_message: %s", resultText(t, res))
	}
	if live.chatID != "ana" || live.text != "salut" {
		t.Fatalf("sender got %q %q", live.chatID, live.text)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "Sent to Ana Pop") || !strings.Contains(text, "message_id=out-42") {
		t.Fatalf("send text: %s", text)
	}
	out := structured(t, res)
	if out["chat_id"] != "ana" || out["message_id"] != "out-42" || out["text"] != "salut" {
		t.Fatalf("send output: %#v", out)
	}
	repeat := call(t, f.session, "send_message", args)
	if repeat.IsError || live.sendCalls != 1 || structured(t, repeat)["message_id"] != "out-42" {
		t.Fatalf("a repeated call did not return the original receipt: %s", resultText(t, repeat))
	}

}

func TestSendMessageUnknownDraft(t *testing.T) {
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: &fakeLive{ready: true}})
	f.seed(t)
	res := call(t, f.session, "send_message", map[string]any{"draft_id": 999, "revision": 1})
	if !res.IsError || !strings.Contains(resultText(t, res), "not found") {
		t.Fatalf("unknown chat: %s", resultText(t, res))
	}
}

func TestSendMessageHiddenUnlessOptedIn(t *testing.T) {
	f := newFixture(t)
	for tool, err := range f.session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name == "send_message" {
			t.Fatal("send_message is registered without opt-in")
		}
	}
	_, err := f.session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"draft_id": 1, "revision": 1},
	})
	if err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("hidden send_message: %v", err)
	}

	_, _, err = (&server{}).sendMessage(context.Background(), nil, sendMessageInput{DraftID: 1, Revision: 1})
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("handler without opt-in: %v", err)
	}
}

func TestSendMessageRegisteredWhenAllowed(t *testing.T) {
	f := newFixtureWithOptions(t, Options{AllowSend: true})
	var tool *mcp.Tool
	for got, err := range f.session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if got.Name == "send_message" {
			tool = got
		}
	}
	if tool == nil {
		t.Fatal("send_message was not registered")
	}
	if tool.Annotations == nil || tool.Annotations.ReadOnlyHint {
		t.Fatal("send_message is marked read-only")
	}
	if !strings.Contains(f.session.InitializeResult().Instructions, "send_message") {
		t.Fatal("instructions omit send_message")
	}
}

func TestSendMessageSessionExpired(t *testing.T) {
	since := time.Date(2026, 10, 25, 8, 12, 0, 0, time.UTC)
	live := &statusLive{fakeLive: fakeLive{ready: true}, expired: true, since: since}
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: live})
	f.seed(t)
	res := call(t, f.session, "send_message", draftArgs(t, f, false))
	if !res.IsError || !strings.Contains(resultText(t, res), "expired") {
		t.Fatalf("expired send: %s", resultText(t, res))
	}
	if live.chatID != "" {
		t.Fatal("the live sender was called for an expired session")
	}
}

func TestArchiveOverviewLiveStatus(t *testing.T) {
	since := time.Date(2026, 10, 25, 8, 12, 0, 0, time.UTC)
	cases := []struct {
		name          string
		connected     bool
		expired       bool
		wantConnected bool
		wantExpired   bool
		want          string
	}{
		{name: "connected", connected: true, wantConnected: true, want: "live: connected since 2026-10-25T08:12:00Z"},
		{name: "disconnected", want: "live: disconnected since 2026-10-25T08:12:00Z"},
		{name: "expired", connected: true, expired: true, wantExpired: true, want: "live: expired since 2026-10-25T08:12:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			live := &statusLive{connected: tc.connected, expired: tc.expired, since: since}
			f := newFixtureWithOptions(t, Options{Live: live})
			res := call(t, f.session, "archive_overview", map[string]any{})
			if res.IsError {
				t.Fatalf("archive_overview: %s", resultText(t, res))
			}
			text := resultText(t, res)
			if !strings.Contains(text, tc.want) {
				t.Fatalf("overview text:\n%s", text)
			}
			out := structured(t, res)
			if out["live_connected"] != tc.wantConnected || out["live_expired"] != tc.wantExpired {
				t.Fatalf("flags: %#v", out)
			}
			if out["live_since"] != "2026-10-25T08:12:00Z" {
				t.Fatalf("since: %#v", out["live_since"])
			}
			if number(t, out, "live_since_ms") != float64(since.UnixMilli()) {
				t.Fatalf("since_ms: %#v", out["live_since_ms"])
			}
		})
	}

	t.Run("connecting", func(t *testing.T) {
		f := newFixtureWithOptions(t, Options{Live: &statusLive{}})
		res := call(t, f.session, "archive_overview", map[string]any{})
		if res.IsError {
			t.Fatalf("archive_overview: %s", resultText(t, res))
		}
		text := resultText(t, res)
		if !strings.Contains(text, "live: connecting") {
			t.Fatalf("overview text:\n%s", text)
		}
		out := structured(t, res)
		if out["live_connected"] != false || out["live_expired"] != false {
			t.Fatalf("flags: %#v", out)
		}
		if _, ok := out["live_since"]; ok {
			t.Fatalf("since set before the first connection: %#v", out["live_since"])
		}
	})
}

type statusLive struct {
	fakeLive
	connected bool
	expired   bool
	since     time.Time
}

func (s *statusLive) LiveStatus() (bool, bool, time.Time) {
	return s.connected, s.expired, s.since
}

func TestSendMessageReportsSenderError(t *testing.T) {
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: &fakeLive{ready: true, err: errors.New("network down")}})
	f.seed(t)
	args := draftArgs(t, f, true)
	res := call(t, f.session, "send_message", args)
	if !res.IsError || !strings.Contains(resultText(t, res), "network down") {
		t.Fatalf("sender error: %s", resultText(t, res))
	}
}

func TestReadMessagesIncludesReactionsAndEdits(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	if err := f.store.UpsertReaction(ctx, store.Reaction{
		ChatID: "ana", MessageID: "m1", SenderID: "mihai", Emoji: "👍", TS: testBase + 6*testMin,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EditMessage(ctx, "ana", "m2", "Da, trimit acum.", testBase+11*testMin); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "ana"})
	if res.IsError {
		t.Fatalf("read_messages: %s", resultText(t, res))
	}
	text := resultText(t, res)
	if !strings.Contains(text, "reactions: 👍 Mihai Ionescu") {
		t.Fatalf("reactions missing from text: %s", text)
	}
	if !strings.Contains(text, "[edited]") || !strings.Contains(text, "Da, trimit acum.") {
		t.Fatalf("edit missing from text: %s", text)
	}
	out := structured(t, res)
	msgs, ok := out["messages"].([]any)
	if !ok {
		t.Fatalf("messages shape: %#v", out["messages"])
	}
	var sawReaction, sawEdit bool
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("message shape: %#v", raw)
		}
		switch m["id"] {
		case "m1":
			reactions, ok := m["reactions"].([]any)
			if !ok || len(reactions) != 1 {
				t.Fatalf("m1 reactions: %#v", m["reactions"])
			}
			r, ok := reactions[0].(map[string]any)
			if !ok || r["emoji"] != "👍" || r["sender_name"] != "Mihai Ionescu" {
				t.Fatalf("reaction shape: %#v", reactions[0])
			}
			sawReaction = true
		case "m2":
			if m["edited"] == "" || m["edited_ms"] == nil {
				t.Fatalf("m2 edit fields: %#v", m)
			}
			sawEdit = true
		}
	}
	if !sawReaction || !sawEdit {
		t.Fatalf("missing message fields: reaction=%v edit=%v", sawReaction, sawEdit)
	}
}

func TestGetAttachment(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "photo.png")
	imageData := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01}
	if err := os.WriteFile(imagePath, imageData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "m1", Path: imagePath, Mime: "image/png",
		Filename: "photo.png", Size: int64(len(imageData)), Kind: "image",
	}); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "get_attachment", map[string]any{"chat_id": "ana", "message_id": "m1"})
	if res.IsError {
		t.Fatalf("get_attachment: %s", resultText(t, res))
	}
	if !strings.Contains(resultText(t, res), imagePath) {
		t.Fatalf("attachment text: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["inline"] != true || out["mime"] != "image/png" || out["path"] != imagePath {
		t.Fatalf("attachment output: %#v", out)
	}
	if len(res.Content) != 2 {
		t.Fatalf("attachment content blocks: %d", len(res.Content))
	}
	image, ok := res.Content[1].(*mcp.ImageContent)
	if !ok || image.MIMEType != "image/png" || len(image.Data) != len(imageData) {
		t.Fatalf("image content: %#v", res.Content[1])
	}

	pdfPath := filepath.Join(dir, "document.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "m2", Path: pdfPath, Mime: "application/pdf",
		Filename: "document.pdf", Size: 8, Kind: "document",
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "get_attachment", map[string]any{"chat_id": "ana", "message_id": "m2"})
	out = structured(t, res)
	if res.IsError || out["inline"] != false || !strings.Contains(resultText(t, res), pdfPath) {
		t.Fatalf("document attachment: %s %#v", resultText(t, res), out)
	}

	res = call(t, f.session, "get_attachment", map[string]any{"chat_id": "ana", "message_id": "missing"})
	if !res.IsError || !strings.Contains(resultText(t, res), "not found") {
		t.Fatalf("missing message: %s", resultText(t, res))
	}
	res = call(t, f.session, "get_attachment", map[string]any{"chat_id": "300", "message_id": "r1"})
	if !res.IsError || !strings.Contains(resultText(t, res), "no downloaded file") {
		t.Fatalf("message without a file: %s", resultText(t, res))
	}

	voicePath := filepath.Join(dir, "note.ogg")
	voiceData := []byte("OggSvoice")
	if err := os.WriteFile(voicePath, voiceData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "m3", Path: voicePath, Mime: "audio/ogg",
		Filename: "note.ogg", Size: int64(len(voiceData)), Kind: "voice",
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "get_attachment", map[string]any{"chat_id": "ana", "message_id": "m3"})
	if res.IsError {
		t.Fatalf("voice attachment: %s", resultText(t, res))
	}
	out = structured(t, res)
	if out["inline"] != true || out["mime"] != "audio/ogg" || out["kind"] != "voice" || out["path"] != voicePath {
		t.Fatalf("voice output: %#v", out)
	}
	audio, ok := res.Content[1].(*mcp.AudioContent)
	if !ok || audio.MIMEType != "audio/ogg" || string(audio.Data) != string(voiceData) {
		t.Fatalf("audio content: %#v", res.Content[1])
	}

	res = call(t, f.session, "get_message", map[string]any{"chat_id": "ana", "message_id": "m3"})
	if res.IsError {
		t.Fatalf("get_message media: %s", resultText(t, res))
	}
	got := resultText(t, res)
	if !strings.Contains(got, voicePath) || !strings.Contains(got, "mime=audio/ogg") || !strings.Contains(got, "kind=voice") {
		t.Fatalf("get_message media text:\n%s", got)
	}
	media, ok := structured(t, res)["media"].(map[string]any)
	if !ok || media["path"] != voicePath || media["mime"] != "audio/ogg" || media["missing"] == true {
		t.Fatalf("get_message media: %#v", structured(t, res)["media"])
	}

	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "gone", SenderID: "ana", TS: testBase + 20*testMin, Text: "", Kind: "media"},
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "get_message", map[string]any{"chat_id": "ana", "message_id": "gone"})
	if res.IsError || !strings.Contains(resultText(t, res), "no media file is stored") {
		t.Fatalf("missing media file: %s", resultText(t, res))
	}
	if _, ok := structured(t, res)["media"]; ok {
		t.Fatalf("empty media payload: %#v", structured(t, res)["media"])
	}

	missingPath := filepath.Join(dir, "not-written.ogg")
	if err := f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "gone", Path: missingPath, Mime: "audio/ogg",
		Filename: "not-written.ogg", Size: 4, Kind: "audio",
	}); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "get_message", map[string]any{"chat_id": "ana", "message_id": "gone"})
	if res.IsError || !strings.Contains(resultText(t, res), "file missing") || !strings.Contains(resultText(t, res), missingPath) {
		t.Fatalf("missing file still returns the path:\n%s", resultText(t, res))
	}
	media, ok = structured(t, res)["media"].(map[string]any)
	if !ok || media["missing"] != true || media["mime"] != "audio/ogg" {
		t.Fatalf("missing file media: %#v", structured(t, res)["media"])
	}
}

func TestInlineImageWithoutMime(t *testing.T) {
	kind, mime := inlineAttachment(&store.Attachment{Kind: "image"})
	if kind != "image" || mime != "application/octet-stream" {
		t.Fatalf("empty mime: %s %s", kind, mime)
	}
	kind, mime = inlineAttachment(&store.Attachment{Kind: "photo", Mime: "image/jpeg"})
	if kind != "image" || mime != "image/jpeg" {
		t.Fatalf("jpeg: %s %s", kind, mime)
	}
	kind, mime = inlineAttachment(&store.Attachment{Kind: "image", Mime: "application/pdf"})
	if kind != "" {
		t.Fatalf("pdf with image kind was inlined as %s", kind)
	}
}

func TestGetAttachmentAlbum(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	dir := t.TempDir()
	page1 := []byte{0xff, 0xd8, 0xff, 0xd9}
	page2 := []byte{0xff, 0xd8, 0xff, 0x00, 0xd9}
	path1 := filepath.Join(dir, "page-1.jpg")
	path2 := filepath.Join(dir, "page-2.jpg")
	if err := os.WriteFile(path1, page1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path2, page2, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "album", Ordinal: 0, Path: path1, Mime: "image/jpeg",
		Filename: "page-1.jpg", Size: int64(len(page1)), Kind: "image",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "album", Ordinal: 1, Path: path2, Mime: "image/jpeg",
		Filename: "page-2.jpg", Size: int64(len(page2)), Kind: "image",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "album", SenderID: "ana", TS: testBase + 30*testMin, Text: "passport", Kind: "media"},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, f.session, "get_attachment", map[string]any{"chat_id": "ana", "message_id": "album"})
	if res.IsError {
		t.Fatalf("album: %s", resultText(t, res))
	}
	text := resultText(t, res)
	if !strings.Contains(text, path1) || !strings.Contains(text, path2) || !strings.Contains(text, "2 attachments") {
		t.Fatalf("album text:\n%s", text)
	}
	out := structured(t, res)
	if out["path"] != path1 || out["inline"] != true || number(t, out, "count") != 2 {
		t.Fatalf("album output: %#v", out)
	}
	listed := items(t, out, "attachments")
	if len(listed) != 2 {
		t.Fatalf("album files: %#v", listed)
	}
	second, ok := listed[1].(map[string]any)
	if !ok || second["path"] != path2 || number(t, second, "ordinal") != 1 {
		t.Fatalf("second page: %#v", listed[1])
	}
	if len(res.Content) != 3 {
		t.Fatalf("album content blocks: %d", len(res.Content))
	}
	firstImage, ok := res.Content[1].(*mcp.ImageContent)
	secondImage, ok2 := res.Content[2].(*mcp.ImageContent)
	if !ok || !ok2 || string(firstImage.Data) != string(page1) || string(secondImage.Data) != string(page2) {
		t.Fatalf("album bytes: %#v %#v", res.Content[1], res.Content[2])
	}

	res = call(t, f.session, "get_message", map[string]any{"chat_id": "ana", "message_id": "album"})
	if res.IsError {
		t.Fatalf("get_message album: %s", resultText(t, res))
	}
	got := resultText(t, res)
	if !strings.Contains(got, path1) || !strings.Contains(got, path2) {
		t.Fatalf("get_message album text:\n%s", got)
	}
	msgOut := structured(t, res)
	media, ok := msgOut["media"].(map[string]any)
	if !ok || media["path"] != path1 {
		t.Fatalf("get_message first file: %#v", msgOut["media"])
	}
	msgFiles := items(t, msgOut, "attachments")
	if len(msgFiles) != 2 {
		t.Fatalf("get_message album files: %#v", msgFiles)
	}
}

func TestMarkReadSendsLiveReceipt(t *testing.T) {
	live := &fakeLive{ready: true}
	f := newFixtureWithOptions(t, Options{Live: live})
	f.seed(t)
	res := call(t, f.session, "mark_read", map[string]any{"chat_id": "ana"})
	if res.IsError {
		t.Fatalf("mark_read: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["receipt_sent"] != true {
		t.Fatalf("receipt_sent: %#v", out)
	}
	if live.readChat != "ana" || live.readUntil == 0 || live.readCalls != 1 {
		t.Fatalf("read receipt call: %#v", live)
	}
	if !strings.Contains(resultText(t, res), "Read receipt sent.") {
		t.Fatalf("mark_read receipt text: %s", resultText(t, res))
	}

	failing := &fakeLive{ready: true, readErr: errors.New("receipt rejected")}
	f2 := newFixtureWithOptions(t, Options{Live: failing})
	f2.seed(t)
	res = call(t, f2.session, "mark_read", map[string]any{"chat_id": "ana"})
	if res.IsError {
		t.Fatalf("mark_read with a failing receipt: %s", resultText(t, res))
	}
	out = structured(t, res)
	if out["receipt_sent"] != false || out["receipt_error"] == "" {
		t.Fatalf("failed receipt output: %#v", out)
	}
	if number(t, out, "unread") != 0 {
		t.Fatalf("local read state was lost: %#v", out)
	}
	if !strings.Contains(resultText(t, res), "Local only; read receipt failed") {
		t.Fatalf("failed receipt text: %s", resultText(t, res))
	}
}
