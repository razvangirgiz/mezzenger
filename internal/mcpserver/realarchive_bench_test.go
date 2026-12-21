package mcpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// TestRealArchiveLatency measures read tools against a copy of a real archive.
// It is skipped unless MEZZENGER_BENCH_DB names a database file. The file is
// copied first, so the source is never written (opening runs migrations and
// semantic_search stores vectors). Nothing is sent anywhere.
//
//	MEZZENGER_BENCH_DB=/path/to/copy.db go test -tags sqlite_fts5 -run TestRealArchiveLatency -v ./internal/mcpserver
//
// Optional: MEZZENGER_BENCH_N (iterations, default 30), MEZZENGER_BENCH_OUT
// (write the results as JSON), MEZZENGER_BENCH_CHAT, MEZZENGER_BENCH_MEDIA
// ("chat_id/message_id" of a message with a stored file).
func TestRealArchiveLatency(t *testing.T) {
	src := os.Getenv("MEZZENGER_BENCH_DB")
	if src == "" {
		t.Skip("set MEZZENGER_BENCH_DB to a copy of a real archive")
	}
	n := 30
	if v, err := strconv.Atoi(os.Getenv("MEZZENGER_BENCH_N")); err == nil && v > 0 {
		n = v
	}
	path := filepath.Join(t.TempDir(), "bench.db")
	copyFile(t, src, path)

	openStart := time.Now()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	openDur := time.Since(openStart)

	srv := New(st, Options{Version: "bench", DBPath: path, Location: time.Local, CompactOutput: os.Getenv("MEZZENGER_BENCH_COMPACT") == "1"})
	left, right := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "bench", Version: "1"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	if os.Getenv("MEZZENGER_BENCH_WRITER") == "1" {
		// Simulate live sync storing messages while tools read: batches of
		// 20 messages in one transaction, back to back.
		wctx, stop := context.WithCancel(ctx)
		defer stop()
		go func() {
			for i := 0; wctx.Err() == nil; i++ {
				batch := make([]store.Message, 20)
				for j := range batch {
					batch[j] = store.Message{ChatID: "bench:writer", ID: fmt.Sprintf("w%d-%d", i, j), SenderID: "bench", TS: time.Now().UnixMilli(), Text: "mesaj de test pentru scriere concurentă", Kind: "text"}
				}
				_ = st.UpsertChat(wctx, store.Chat{ID: "bench:writer", Kind: "individual", Name: "Writer"})
				_ = st.UpsertMessages(wctx, batch)
			}
		}()
	}
	chat := envOr("MEZZENGER_BENCH_CHAT", busiestChat(t, path))
	media := os.Getenv("MEZZENGER_BENCH_MEDIA")
	if media == "" {
		media = someAttachment(t, path)
	}
	mediaChat, mediaMsg, _ := strings.Cut(media, "/")

	call := func(name string, args map[string]any) (time.Duration, int, *mcp.CallToolResult) {
		start := time.Now()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		d := time.Since(start)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError {
			t.Fatalf("%s returned an error: %s", name, resultTextOf(res))
		}
		raw, _ := json.Marshal(res)
		return d, len(raw), res
	}

	// The second page cursor comes from a first call.
	_, _, first := call("read_messages", map[string]any{"chat_id": chat, "limit": 30})
	cursor := ""
	if sc, ok := first.StructuredContent.(map[string]any); ok {
		cursor, _ = sc["next_cursor"].(string)
	}

	type bcase struct {
		label string
		tool  string
		args  map[string]any
	}
	since := time.Now().AddDate(0, 0, -21).Format("2006-01-02")
	cases := []bcase{
		{"search", "search", map[string]any{"query": "transport"}},
		{"search_messages", "search_messages", map[string]any{"query": "transport"}},
		{"search_messages chat", "search_messages", map[string]any{"query": "multumesc", "chat_id": chat}},
		{"semantic_search", "semantic_search", map[string]any{"query": "cand ajunge cainele"}},
		{"read_messages", "read_messages", map[string]any{"chat_id": chat, "limit": 30}},
		{"read_messages cursor", "read_messages", map[string]any{"chat_id": chat, "limit": 30, "cursor": cursor}},
		{"read_messages since", "read_messages", map[string]any{"chat_id": chat, "since": since, "limit": 100}},
		{"catch_up", "catch_up", map[string]any{}},
		{"unread_digest", "unread_digest", map[string]any{}},
		{"list_chats", "list_chats", map[string]any{}},
		{"find_contacts", "find_contacts", map[string]any{"name": "an"}},
		{"get_message", "get_message", map[string]any{"chat_id": mediaChat, "message_id": mediaMsg}},
		{"get_attachment", "get_attachment", map[string]any{"chat_id": mediaChat, "message_id": mediaMsg}},
		{"work_inbox", "work_inbox", map[string]any{}},
	}

	type row struct {
		Label   string  `json:"label"`
		FirstMS float64 `json:"first_ms"`
		P50MS   float64 `json:"p50_ms"`
		P95MS   float64 `json:"p95_ms"`
		MaxMS   float64 `json:"max_ms"`
		Bytes   int     `json:"bytes"`
		Text    int     `json:"text_bytes"`
		Struct  int     `json:"structured_bytes"`
	}
	var rows []row
	for _, c := range cases {
		firstDur, bytes, res := call(c.tool, c.args)
		structured, _ := json.Marshal(res.StructuredContent)
		textLen := len(resultTextOf(res))
		ds := make([]time.Duration, 0, n)
		for i := 0; i < n; i++ {
			d, _, _ := call(c.tool, c.args)
			ds = append(ds, d)
		}
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		rows = append(rows, row{
			Label: c.label, FirstMS: ms(firstDur), P50MS: ms(pct(ds, 50)), P95MS: ms(pct(ds, 95)),
			MaxMS: ms(ds[len(ds)-1]), Bytes: bytes, Text: textLen, Struct: len(structured),
		})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "open %.1f ms, n=%d, chat=%s\n", ms(openDur), n, chat)
	fmt.Fprintf(&b, "%-22s %9s %9s %9s %9s %9s %9s %9s\n", "tool", "first", "p50", "p95", "max", "bytes", "text", "struct")
	for _, r := range rows {
		fmt.Fprintf(&b, "%-22s %9.2f %9.2f %9.2f %9.2f %9d %9d %9d\n", r.Label, r.FirstMS, r.P50MS, r.P95MS, r.MaxMS, r.Bytes, r.Text, r.Struct)
	}
	t.Log("\n" + b.String())
	if out := os.Getenv("MEZZENGER_BENCH_OUT"); out != "" {
		raw, _ := json.MarshalIndent(map[string]any{"open_ms": ms(openDur), "n": n, "rows": rows}, "", "  ")
		if err := os.WriteFile(out, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func pct(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := (len(sorted)*p + 99) / 100
	if i < 1 {
		i = 1
	}
	return sorted[i-1]
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err = out.Close(); err != nil {
		t.Fatal(err)
	}
}

func benchQuery(t *testing.T, path, query string) string {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v string
	if err = db.QueryRow(query).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func busiestChat(t *testing.T, path string) string {
	return benchQuery(t, path, `SELECT chat_id FROM messages GROUP BY chat_id ORDER BY COUNT(*) DESC LIMIT 1`)
}

func someAttachment(t *testing.T, path string) string {
	return benchQuery(t, path, `SELECT chat_id || '/' || message_id FROM attachments ORDER BY rowid DESC LIMIT 1`)
}
