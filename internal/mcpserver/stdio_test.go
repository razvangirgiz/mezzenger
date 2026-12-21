package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// TestStdioServer builds the real binary and speaks JSON-RPC to it, so the
// transport, the CLI flags and the shutdown path are covered, not just the
// in-memory transport used by the other tests.
func TestStdioServer(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	bin := buildTestBinary(t)
	dir := t.TempDir()

	dbPath := filepath.Join(dir, "e2e.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	seed := context.Background()
	if err := st.UpsertContact(seed, "ana", "Ana Pop"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(seed, store.Chat{ID: "ana", Kind: "individual", LastActivity: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(seed, []store.Message{{
		ChatID: "ana", ID: "1", SenderID: "ana", TS: 1000, Text: "salut", Kind: "text",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(ctx, bin, "-db", dbPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	enc := json.NewEncoder(stdin)
	dec := json.NewDecoder(bufio.NewReader(stdout))
	send := func(v any) {
		t.Helper()
		if err := enc.Encode(v); err != nil {
			t.Fatal(err)
		}
	}
	readID := func(id int) map[string]any {
		t.Helper()
		for {
			var msg map[string]any
			if err := dec.Decode(&msg); err != nil {
				t.Fatalf("read: %v (stderr: %s)", err, stderr.String())
			}
			if n, ok := msg["id"].(float64); ok && int(n) == id {
				return msg
			}
		}
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "stdio-test", "version": "1"},
		},
	})
	init := readID(1)
	result, _ := init["result"].(map[string]any)
	if result == nil {
		t.Fatalf("initialize failed: %#v", init)
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "mezzenger" {
		t.Fatalf("serverInfo: %#v", info)
	}
	send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "catch_up", "arguments": map[string]any{}},
	})
	resp := readID(2)
	text := resultTextFromJSON(t, resp)
	if !strings.Contains(text, "Ana Pop") || !strings.Contains(text, "salut") {
		t.Fatalf("catch_up over stdio: %s", text)
	}

	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("exit: %v (stderr: %s)", err, stderr.String())
	}
}

var (
	testBinaryOnce sync.Once
	testBinaryPath string
	testBinaryErr  error
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	testBinaryOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mezzenger-e2e-")
		if err != nil {
			testBinaryErr = err
			return
		}
		testBinaryPath = filepath.Join(dir, "mezzenger")
		build := exec.Command("go", "build", "-tags", "sqlite_fts5", "-o", testBinaryPath, "./cmd/mezzenger")
		build.Dir = "../.."
		out, err := build.CombinedOutput()
		if err != nil {
			testBinaryErr = fmt.Errorf("build: %v\n%s", err, out)
		}
	})
	if testBinaryErr != nil {
		t.Fatal(testBinaryErr)
	}
	return testBinaryPath
}

func copyDB(t *testing.T, src, dst string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		in, err := os.ReadFile(src + suffix)
		if err != nil {
			if os.IsNotExist(err) && suffix != "" {
				continue
			}
			t.Fatal(err)
		}
		if err = os.WriteFile(dst+suffix, in, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

type stdioClient struct {
	cmd    *exec.Cmd
	enc    *json.Encoder
	dec    *json.Decoder
	stderr *bytes.Buffer
	stdin  io.WriteCloser
	next   int
}

func startStdio(t *testing.T, bin, dbPath string, flags ...string) *stdioClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, append([]string{"-db", dbPath}, flags...)...)
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &stdioClient{
		cmd:    cmd,
		enc:    json.NewEncoder(stdin),
		dec:    json.NewDecoder(bufio.NewReader(stdout)),
		stderr: stderr,
		stdin:  stdin,
		next:   1,
	}
	c.send(t, map[string]any{
		"jsonrpc": "2.0", "id": c.id(), "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "stdio-test", "version": "1"},
		},
	})
	init := c.readID(t, 1)
	if init["result"] == nil {
		t.Fatalf("initialize failed: %#v stderr=%s", init, stderr.String())
	}
	c.send(t, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return c
}

func (c *stdioClient) id() int {
	c.next++
	return c.next - 1
}

func (c *stdioClient) send(t *testing.T, v any) {
	t.Helper()
	if err := c.enc.Encode(v); err != nil {
		t.Fatal(err)
	}
}

func (c *stdioClient) readID(t *testing.T, id int) map[string]any {
	t.Helper()
	for {
		var msg map[string]any
		if err := c.dec.Decode(&msg); err != nil {
			t.Fatalf("read: %v (stderr: %s)", err, c.stderr.String())
		}
		if n, ok := msg["id"].(float64); ok && int(n) == id {
			return msg
		}
	}
}

func (c *stdioClient) callTool(t *testing.T, name string, args map[string]any) (string, bool) {
	t.Helper()
	id := c.id()
	c.send(t, map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	msg := c.readID(t, id)
	result, _ := msg["result"].(map[string]any)
	if result == nil {
		t.Fatalf("%s: %#v stderr=%s", name, msg, c.stderr.String())
	}
	isError, _ := result["isError"].(bool)
	return resultTextFromJSON(t, msg), isError
}

func (c *stdioClient) toolNames(t *testing.T) []string {
	t.Helper()
	id := c.id()
	c.send(t, map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/list",
		"params": map[string]any{},
	})
	msg := c.readID(t, id)
	result, _ := msg["result"].(map[string]any)
	if result == nil {
		t.Fatalf("tools/list: %#v", msg)
	}
	raw, _ := result["tools"].([]any)
	names := make([]string, 0, len(raw))
	for _, item := range raw {
		tool, _ := item.(map[string]any)
		name, _ := tool["name"].(string)
		names = append(names, name)
	}
	return names
}

func (c *stdioClient) close(t *testing.T) {
	t.Helper()
	if err := c.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.cmd.Wait(); err != nil {
		t.Fatalf("exit: %v (stderr: %s)", err, c.stderr.String())
	}
}

func TestContactTagsOnBuiltBinary(t *testing.T) {
	bin := buildTestBinary(t)
	dir := t.TempDir()
	original := filepath.Join(dir, "original.db")
	st, err := store.Open(original)
	if err != nil {
		t.Fatal(err)
	}
	if !st.UsesFTS() {
		// The binary is built with FTS5 and adds the index; this lite test
		// process could not reopen the copy afterwards.
		st.Close()
		t.Skip("needs -tags sqlite_fts5")
	}
	ctx := context.Background()
	if err = st.UpsertContact(ctx, "ana", "Ana Pop"); err != nil {
		t.Fatal(err)
	}
	if err = st.UpsertChat(ctx, store.Chat{ID: "ana", Kind: "individual", Name: "Ana Pop", LastActivity: 1000}); err != nil {
		t.Fatal(err)
	}
	if err = st.UpsertMessages(ctx, []store.Message{{
		ChatID: "ana", ID: "1", SenderID: "ana", TS: 1000, Text: "looking for a cat", Kind: "text",
	}}); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(dir, "copy.db")
	copyDB(t, original, copied)

	client := startStdio(t, bin, copied, "-compact-tools=false")
	names := client.toolNames(t)
	seen := map[string]bool{}
	for _, name := range names {
		seen[name] = true
	}
	if seen["send_message"] {
		t.Fatal("send_message is registered without the opt-in")
	}
	for _, name := range []string{"set_contact_tag", "suggest_contact_tags", "accept_tag_suggestion", "get_contact", "list_contacts_by_tag"} {
		if !seen[name] {
			t.Fatalf("tool %s missing from the binary: %v", name, names)
		}
	}

	suggest, isErr := client.callTool(t, "suggest_contact_tags", map[string]any{})
	if isErr || !strings.Contains(suggest, "adoptator") || strings.Contains(suggest, "personal") {
		t.Fatalf("suggest: %s", suggest)
	}
	match := regexp.MustCompile(`id=(\d+)\s+ana\s+Ana Pop\s+adoptator`).FindStringSubmatch(suggest)
	if match == nil {
		t.Fatalf("no proposal id:\n%s", suggest)
	}
	var id int64
	if _, err = fmt.Sscan(match[1], &id); err != nil {
		t.Fatal(err)
	}
	accepted, isErr := client.callTool(t, "accept_tag_suggestion", map[string]any{"id": id})
	if isErr || !strings.Contains(accepted, "accepted") {
		t.Fatalf("accept: %s", accepted)
	}
	got, isErr := client.callTool(t, "get_contact", map[string]any{"contact_id": "ana"})
	if isErr || !strings.Contains(got, "adoptator (suggested_accepted)") || !strings.Contains(got, "Ana Pop") {
		t.Fatalf("get: %s", got)
	}
	note, isErr := client.callTool(t, "set_contact_note", map[string]any{"contact_id": "ana", "note": "from the binary"})
	if isErr || !strings.Contains(note, "Note set") {
		t.Fatalf("note: %s", note)
	}
	listed, isErr := client.callTool(t, "list_contacts_by_tag", map[string]any{"tag": "Adoptator"})
	if isErr || !strings.Contains(listed, "ana") || !strings.Contains(listed, "from the binary") {
		t.Fatalf("list: %s", listed)
	}
	chats, isErr := client.callTool(t, "list_chats", map[string]any{"contact_tag": "adoptator"})
	if isErr || !strings.Contains(chats, "ana") {
		t.Fatalf("list_chats: %s", chats)
	}
	digest, isErr := client.callTool(t, "unread_digest", map[string]any{"contact_tag": "adoptator"})
	if isErr || !strings.Contains(digest, "contact tag: adoptator") || !strings.Contains(digest, "looking for a cat") {
		t.Fatalf("digest: %s", digest)
	}
	client.close(t)

	untouched, err := store.Open(original)
	if err != nil {
		t.Fatal(err)
	}
	defer untouched.Close()
	originalProfile, err := untouched.GetContact(ctx, "ana")
	if err != nil {
		t.Fatal(err)
	}
	if len(originalProfile.Tags) != 0 || originalProfile.Note != "" {
		t.Fatalf("original database was written: %+v", originalProfile)
	}
	served, err := store.Open(copied)
	if err != nil {
		t.Fatal(err)
	}
	defer served.Close()
	copyProfile, err := served.GetContact(ctx, "ana")
	if err != nil {
		t.Fatal(err)
	}
	if len(copyProfile.Tags) != 1 || copyProfile.Tags[0].Tag.String() != "adoptator" || copyProfile.Tags[0].Source != store.SourceSuggestedAccepted {
		t.Fatalf("copy tags: %+v", copyProfile.Tags)
	}
	if copyProfile.Note != "from the binary" {
		t.Fatalf("copy note: %q", copyProfile.Note)
	}
	t.Logf("binary suggest:\n%s", suggest)
	t.Logf("binary get_contact:\n%s", got)
	t.Logf("binary digest:\n%s", digest)
}

func resultTextFromJSON(t *testing.T, msg map[string]any) string {
	t.Helper()
	result, _ := msg["result"].(map[string]any)
	if result == nil {
		t.Fatalf("no result: %#v", msg)
	}
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("no content: %#v", result)
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	return text
}
