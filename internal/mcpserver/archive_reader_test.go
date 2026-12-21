package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestArchiveReaderVisibleSearch(t *testing.T) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "archive.db")
	st, err := store.Open(path)
	must(err)
	defer st.Close()
	for id, name := range map[string]string{"111": "Ioana Public", "222": "Mirela Hidden", "333": "Octavian Hidden", "444": "Team"} {
		kind := "individual"
		if id == "444" {
			kind = "group"
		} else {
			must(st.UpsertContact(ctx, id, name))
		}
		must(st.UpsertChat(ctx, store.Chat{ID: id, Name: name, Kind: kind}))
	}
	// Imports may have no chat_participants or a different chat ID than the peer.
	must(st.UpsertChat(ctx, store.Chat{ID: "orphan", Name: "Hidden alias", Kind: "individual"}))
	must(st.UpsertContact(ctx, "555", "Sorina Hidden"))
	must(st.UpsertMessages(ctx, []store.Message{
		{ChatID: "444", SenderID: "555", ID: "secret-no-catchup", TS: testBase + 2*testMin, Kind: "text", Text: "excursie Sorina"},
		{ChatID: "orphan", SenderID: "333", ID: "secret-peer", TS: testBase, Kind: "text", Text: "excursie"},
		{ChatID: "orphan", FromMe: true, ID: "secret-outgoing", TS: testBase + testMin, Kind: "text", Text: "excursie"},
		{ChatID: "111", SenderID: "111", ID: "direct", TS: testBase, Kind: "text", Text: "excursie Ljubljana"},
		{ChatID: "222", SenderID: "222", ID: "secret-chat", TS: testBase, Kind: "text", Text: "excursie Mirela"},
		{ChatID: "333", SenderID: "333", ID: "secret-private", TS: testBase, Kind: "text", Text: "excursie Octavian"},
		{ChatID: "444", SenderID: "111", ID: "allowed", TS: testBase, Kind: "media"},
		{ChatID: "444", SenderID: "333", ID: "secret-author", TS: testBase + testMin, Kind: "text", Text: "excursie detalii"},
	}))
	_, err = st.SetMediaText(ctx, "444", "allowed", store.MediaTextTranscript, "excursie plăcută", "")
	must(err)
	_, err = st.SetChatLabel(ctx, "222", "no-catchup")
	must(err)
	_, err = st.SetContactTag(ctx, "555", "no-catchup")
	must(err)
	_, err = st.SetContactTag(ctx, "333", "private")
	must(err)
	srv, err := NewArchiveReader(path, "test")
	must(err)
	c := connectNamedClient(t, srv, "codex")
	tools, err := c.ListTools(ctx, nil)
	must(err)
	if len(tools.Tools) != 2 {
		t.Fatalf("tools %v", tools.Tools)
	}
	for _, tool := range tools.Tools {
		if (tool.Name != "search" && tool.Name != "find_contact") || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%+v", tool)
		}
	}
	check := func(tool string, args map[string]any, want int) map[string]any {
		t.Helper()
		res := call(t, c, tool, args)
		if res.IsError {
			t.Fatal(resultText(t, res))
		}
		all, err := json.Marshal(res)
		must(err)
		for _, marker := range []string{"secret-", "Hidden", "detalii", "media_note", "attachments", "no_catchup_omitted", "private_omitted"} {
			if strings.Contains(string(all), marker) {
				t.Fatalf("leaked %q in %s", marker, all)
			}
		}
		out := structured(t, res)
		if got := len(items(t, out, "matches")); got != want {
			t.Fatalf("%v got %d want %d: %s", args, got, want, all)
		}
		return out
	}
	for _, mode := range []string{"words", "auto", "hybrid"} {
		out := check("search", map[string]any{"query": "excursie", "match": mode, "include_context": true, "full_text": true, "limit": 25, "since": "2000-01-01", "until": "2099-12-31"}, 2)
		if out["private_authors_filtered"] != true || (mode == "hybrid" && out["mode"] != "keyword_fallback") {
			t.Fatalf("metadata %+v", out)
		}
		check("search", map[string]any{"query": "Mirela", "match": mode}, 0)
		check("search", map[string]any{"query": "Sorina", "match": mode}, 0)
	}
	for name, want := range map[string]int{"Ioana": 1, "Mirela": 0, "Octavian": 0} {
		check("find_contact", map[string]any{"name": name, "kind": "person", "limit": 5}, want)
	}
	// A spelling or a name supplied by the caller must never opt in a
	// restricted chat. This also excludes the public group's indexed media.
	concepts := map[string]any{"query": "excursie Mirela Sorina", "match": "words", "concepts": [][]string{{"excursion", "excursie"}, {"Mirela"}, {"Octavian"}, {"Sorina"}}, "include_context": true, "full_text": true}
	out := check("search", concepts, 1)
	if out["mode"] != "words" || out["contexts"] != nil || out["private_authors_filtered"] != true || out["query"] != concepts["query"] || out["has_more"] != nil {
		t.Fatalf("unexpected concept result %+v", out)
	}
	// The same MCP session must pick up a new restriction in the WAL.
	_, err = st.SetContactTag(ctx, "111", "private")
	must(err)
	check("search", map[string]any{"query": "excursie"}, 0)
	check("search", concepts, 0)
	check("find_contact", map[string]any{"name": "Ioana"}, 0)
	for _, args := range []map[string]any{
		{"query": "excursie", "chat_id": "222"}, {"query": "excursie", "from": "111"}, {"query": "excursie", "tag": "private"}, {"query": "excursie", "match": "image"},
	} {
		res, err := c.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: args})
		if err == nil && !res.IsError {
			t.Errorf("accepted unsafe arguments %v", args)
		}
	}
}

func TestArchiveReaderCLI(t *testing.T) {
	bin := buildTestBinary(t)
	path := filepath.Join(t.TempDir(), "closed.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "must-not-create.db")
	bad := exec.Command(bin, "serve", "-db", missing, "-archive-only", "true", "-read-only")
	if err := bad.Run(); err == nil {
		t.Fatal("accepted a misplaced read-only flag")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("opened a writable database after a malformed flag")
	}
	t.Setenv("MEZZENGER_ALLOW_SEND", "1")
	t.Setenv("MEZZENGER_WEBHOOK_URL", ":bad")
	t.Setenv("MEZZENGER_EMBED", "invalid")
	t.Setenv("MEZZENGER_COMPACT_OUTPUT", "1")
	for _, flags := range [][]string{{"-read-only", "-db", path}, {"-read-only", "-archive-only"}, {"-read-only", "-db", path, "-archive-only", "-allow-send"}} {
		cmd := exec.Command(bin, append([]string{"serve"}, flags...)...)
		if err := cmd.Run(); err == nil {
			t.Errorf("accepted %v", flags)
		}
	}
	c := startStdio(t, bin, path, "-archive-only", "-read-only")
	defer c.close(t)
	if got := c.toolNames(t); len(got) != 2 {
		t.Fatalf("tools %v", got)
	}
	if text, bad := c.callTool(t, "search", map[string]any{"query": "voyage", "match": "words", "concepts": [][]string{{"voyage", "travel"}}}); bad {
		t.Fatal(text)
	}
	if text, bad := c.callTool(t, "search", map[string]any{"query": "voyage"}); bad {
		t.Fatal(text)
	}
}

func TestArchiveConceptRanking(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for id, name := range map[string]string{"a": "Mihai", "b": "Diana", "g": "Excursie"} {
		kind := "individual"
		if id == "g" {
			kind = "group"
		}
		must(f.store.UpsertChat(ctx, store.Chat{ID: id, Kind: kind, Name: name}))
	}
	must(f.store.UpsertMessages(ctx, []store.Message{
		{ID: "old", ChatID: "a", SenderID: "a", Kind: "text", TS: testBase - 1, Text: "Câini plată dus"},
		{ID: "mixed", ChatID: "a", SenderID: "a", Kind: "text", TS: testBase, Text: "Câini, PAYMENT. dus"},
		{ID: "rare", ChatID: "a", SenderID: "a", Kind: "text", TS: testBase + 1, Text: "cost rambursat"},
		{ID: "short", ChatID: "b", SenderID: "b", Kind: "text", TS: testBase + 2, Text: "Payment"},
		{ID: "repeat", ChatID: "a", SenderID: "a", Kind: "text", TS: testBase + 3, Text: "plată payment plată"},
		{ID: "substring", ChatID: "a", SenderID: "a", Kind: "text", TS: testBase + 4, Text: "neplata"},
		{ID: "nameonly", ChatID: "b", SenderID: "b", Kind: "text", TS: testBase + 5, Text: "Bună"},
		{ID: "removed", ChatID: "a", SenderID: "a", Kind: "unsent", TS: testBase + 6, Text: "plata"},
		{ID: "attachment", ChatID: "a", SenderID: "a", Kind: "media", TS: testBase + 7, Text: "plata"},
		{ID: "group", ChatID: "g", SenderID: "b", Kind: "text", TS: testBase + 8, Text: "plata"},
		{ID: "future", ChatID: "a", SenderID: "a", Kind: "text", TS: testBase + 9, Text: "Câini plată dus"},
	}))
	srv, err := NewArchiveReader(f.path, "test")
	must(err)
	c := connectNamedClient(t, srv, "codex")
	args := map[string]any{"query": "Ce plată pentru câini a fost rambursată?", "match": "words", "concepts": [][]string{{"plata", "payment"}, {"caini"}, {"rambursat"}, {"diana"}}, "since": "2026-10-20T09:00:00Z", "until": "2026-10-20T09:00:00.009Z", "include_context": true, "limit": 3}
	out := structured(t, call(t, c, "search", args))
	matches := items(t, out, "matches")
	if len(matches) != 3 || out["has_more"] != true || out["contexts"] != nil || out["scan_capped"] != nil {
		t.Fatalf("metadata %+v", out)
	}
	for i, id := range []string{"mixed", "rare", "short"} {
		msg := matches[i].(map[string]any)["message"].(map[string]any)
		if msg["id"] != id {
			t.Fatalf("rank %d want %s: %+v", i, id, out)
		}
	}
	args["limit"] = 50
	out = structured(t, call(t, c, "search", args))
	if number(t, out, "count") != 4 || out["has_more"] != nil {
		t.Fatalf("unexpected matches %+v", out)
	}
	// The ordinary server should not advertise or accept the archive-only mode.
	res, err := f.session.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: args})
	if err == nil && !res.IsError {
		t.Fatal("ordinary search accepted archive concepts")
	}
	for _, bad := range []map[string]any{
		{"query": "", "match": "words", "concepts": [][]string{{"a"}}},
		{"query": "ok", "match": "hybrid", "concepts": [][]string{{"a"}}},
		{"query": "ok", "match": "words", "concepts": [][]string{{"a"}}, "limit": 51},
		{"query": "ok", "match": "words", "concepts": [][]string{{"a"}}, "since": "2026-11-01", "until": "2026-09-10"},
		{"query": "ok", "match": "words", "concepts": [][]string{{"a"}}, "chat_id": "a"},
		{"query": "ok", "match": "words", "concepts": [][]string{{"a.*"}}},
	} {
		res, err := c.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: bad})
		if err == nil && !res.IsError {
			t.Errorf("accepted invalid request %v", bad)
		}
	}
}

func TestArchiveReaderKeepsPrivateContactHiddenAfterLink(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "archive.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seedLinkChatPair(t, st)
	if _, err = st.SetContactTag(ctx, "p:ana", "private"); err != nil {
		t.Fatal(err)
	}
	srv, err := NewArchiveReader(path, "test")
	if err != nil {
		t.Fatal(err)
	}
	c := connectNamedClient(t, srv, "codex")
	check := func(query string, want int) {
		t.Helper()
		res := call(t, c, "search", map[string]any{"query": query, "match": "words"})
		if res.IsError {
			t.Fatal(resultText(t, res))
		}
		if got := len(items(t, structured(t, res), "matches")); got != want {
			t.Fatalf("%s: got %d visible matches, want %d", query, got, want)
		}
	}
	check("old", 0)
	check("new", 1)
	if _, err = st.LinkChat(ctx, "fb:archive:ana", "fb:live:222"); err != nil {
		t.Fatal(err)
	}
	check("old", 0)
	check("new", 0)
}
