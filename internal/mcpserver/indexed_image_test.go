package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/razvangirgiz/mezzenger/internal/mediaproc"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestIndexedImageSearch(t *testing.T) {
	ctx := context.Background()
	f := newFixtureWithOptions(t, Options{CompactTools: true, VisualExtractor: func(context.Context, string, string) (*mediaproc.VisualExtract, error) {
		t.Error("an indexed image must not use a file extractor")
		return nil, nil
	}})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, chat := range []string{"origin", "gallery", "restricted", "muted"} {
		must(f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "group", Name: chat}))
	}
	must(f.store.UpsertContact(ctx, "hidden", "Hidden Member"))
	_, err := f.store.SetContactTag(ctx, "hidden", "private")
	must(err)
	_, err = f.store.SetChatLabel(ctx, "restricted", "private")
	must(err)
	_, err = f.store.SetChatLabel(ctx, "muted", "no-catchup")
	must(err)
	end := time.Date(2024, 10, 27, 23, 0, 0, 0, time.UTC).UnixMilli()
	add := func(chat, id, sender string, ts int64, ordinal int, vec []byte) {
		t.Helper()
		must(f.store.UpsertMessages(ctx, []store.Message{{ChatID: chat, ID: id, SenderID: sender, Kind: "media", TS: ts, Text: id}}))
		a := store.Attachment{ChatID: chat, MessageID: id, Ordinal: ordinal, Kind: "image", Mime: "image/jpeg", Path: filepath.Join(t.TempDir(), "never-open.jpg")}
		must(f.store.UpsertAttachment(ctx, a))
		must(f.store.SetVisualIndex(ctx, store.VisualFeature{ChatID: chat, MessageID: id, Ordinal: ordinal, Model: "test", Dims: len(vec), FullVec: vec, SourceHash: store.SingleAttachmentSourceHash(a)}))
	}
	same := []byte{127, 0}
	add("origin", "sample", "member", end+10, 0, same)
	add("origin", "sample", "member", end+10, 1, []byte{0, 127})
	add("gallery", "different", "member", end-10, 0, []byte{0, 127})
	add("gallery", "hidden-source", "hidden", end-2, 0, same)
	add("gallery", "copy", "member", end-1, 0, same)
	add("gallery", "tomorrow", "member", end, 0, same)
	add("restricted", "restricted-source", "member", end-4, 0, same)
	add("restricted", "restricted-copy", "member", end-3, 0, same)
	add("muted", "silent", "member", end-5, 0, same)
	add("gallery", "unindexed", "member", end-7, 0, nil)
	run := func(tool string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := f.session.CallTool(ctx, &mcp.CallToolParams{Meta: mcp.Meta{RemoteClientMeta: true}, Name: tool, Arguments: args})
		must(err)
		return res
	}
	for _, tool := range []string{"search", "search_by_image"} {
		args := map[string]any{"since": "2024-10-27", "until": "2024-10-27", "timezone": "Europe/Berlin"}
		if tool == "search" {
			args["match"] = "image"
			args["query"] = "sample"
		} else {
			args["message_id"] = "sample"
		}
		r := run(tool, args)
		if r.IsError {
			t.Fatal(resultText(t, r))
		}
		raw, _ := json.Marshal(r.StructuredContent)
		for _, value := range []string{string(raw), resultText(t, r)} {
			if !strings.Contains(value, "copy") || !strings.Contains(value, "exact") {
				t.Fatalf("%s missing match: %s", tool, value)
			}
			for _, bad := range []string{"hidden-source", "Hidden Member", "restricted", "silent", "tomorrow", "never-open.jpg"} {
				if strings.Contains(value, bad) {
					t.Errorf("%s leaked %q: %s", tool, bad, value)
				}
			}
		}
		args["image_ordinal"] = 1
		if got := resultText(t, run(tool, args)); !strings.Contains(got, "(id different)") {
			t.Error(got)
		}
	}
	// Hidden matches and the source sort ahead of the best visible one.
	for i, id := range []string{"new1", "new2", "new3", "new4"} {
		add("restricted", id, "member", end+int64(i)+1, 0, same)
	}
	r := run("search", map[string]any{"query": "sample", "match": "image", "limit": 1, "include_context": false})
	if r.IsError || !strings.Contains(resultText(t, r), "(id tomorrow)") {
		t.Fatalf("source displaced match: %s", resultText(t, r))
	}
	r = run("search", map[string]any{"query": "restricted-source", "match": "image", "chat_id": "restricted"})
	if r.IsError || !strings.Contains(resultText(t, r), "(id restricted-copy)") {
		t.Fatalf("explicit single private chat: %s", resultText(t, r))
	}
	for _, args := range []map[string]any{
		{"query": "restricted-source"}, {"query": "restricted-source", "image_chat_id": "restricted"}, {"query": "restricted-source", "chat_id": []string{"restricted", "gallery"}},
		{"query": "hidden-source", "from": "hidden"}, {"query": "hidden-source", "chat_id": "origin"},
		{"query": "sample", "image_ordinal": -1}, {"query": "sample", "image_ordinal": 42}, {"query": "sample", "intent": "other"},
		{"query": "sample", "cursor": "obsolete"}, {"query": "unindexed"}, {"query": ""}, {"query": "/tmp/never-open.jpg"},
	} {
		args["match"] = "image"
		if r := run("search", args); !r.IsError || strings.Contains(resultText(t, r), "restricted-source") {
			t.Errorf("unsafe source %+v: %s", args, resultText(t, r))
		}
	}
	add("restricted", "sample", "member", end-10, 0, same)
	if r := run("search", map[string]any{"query": "sample", "match": "image"}); !r.IsError || strings.Contains(resultText(t, r), "restricted") {
		t.Error("ambiguous id disclosed chat ids")
	}
	if r := run("search", map[string]any{"query": "sample", "match": "image", "image_chat_id": "origin"}); r.IsError {
		t.Error(resultText(t, r))
	}
	must(f.store.UpsertMessages(ctx, []store.Message{{ChatID: "origin", ID: "sample", Kind: "unsent", TS: end + 10}}))
	if r := run("search", map[string]any{"query": "sample", "match": "image", "image_chat_id": "origin"}); !r.IsError {
		t.Error("unsent source allowed")
	}
	status := run("get_status", map[string]any{})
	if !strings.Contains(resultText(t, status), "match=image") {
		t.Errorf("missing indexed photo hint: %s", resultText(t, status))
	}
	if r := run("search_by_image", map[string]any{"message_id": "copy", "data_base64": "YWJj"}); !r.IsError {
		t.Error("mixed sources accepted")
	}
}

func TestGatewayVisualFileGuard(t *testing.T) {
	f := newFixture(t)
	cs := connectNamedClient(t, New(f.store, Options{}), "mezzenger-gateway")
	path := filepath.Join(t.TempDir(), "query.jpg")
	if err := os.WriteFile(path, []byte{0xff, 0xd8, 0xff, 0xe0}, 0600); err != nil {
		t.Fatal(err)
	}
	r := call(t, cs, "search_by_image", map[string]any{"file_path": path})
	if !r.IsError || !strings.Contains(resultText(t, r), "remote") {
		t.Fatalf("gateway without metadata can probe file_path: %s", resultText(t, r))
	}
	for _, args := range []map[string]any{{"query": "source", "match": "image", "file_path": path}, {"query": "source", "match": "image", "data_base64": "YWJj"}} {
		r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "search", Arguments: args})
		if err == nil && !r.IsError {
			t.Error("search accepts an external image")
		}
	}
}

func TestVisualArchiveFilesRequireMessageID(t *testing.T) {
	f := newFixtureWithOptions(t, Options{VisualExtractor: func(context.Context, string, string) (*mediaproc.VisualExtract, error) {
		t.Error("restricted image reached extractor")
		return nil, nil
	}})
	media := filepath.Join(filepath.Dir(f.path), "media")
	if err := os.Mkdir(media, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(media, "photo.jpg")
	if err := os.WriteFile(path, []byte{0xff, 0xd8, 0xff, 0xe0}, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	paths := []string{path, link}
	// On case-insensitive volumes EvalSymlinks can preserve a caller's spelling.
	variant := filepath.Join(strings.ToUpper(filepath.Dir(f.path)), "media", "photo.jpg")
	if _, err := os.Stat(variant); err == nil {
		paths = append(paths, variant)
	}
	for _, p := range paths {
		r := call(t, f.session, "search_by_image", map[string]any{"file_path": p})
		if !r.IsError || !strings.Contains(resultText(t, r), "restricted") {
			t.Errorf("path guard failed: %s", resultText(t, r))
		}
	}
}

func TestRemoteVisualErrorRedaction(t *testing.T) {
	f := newFixtureWithOptions(t, Options{VisualExtractor: func(_ context.Context, _ string, path string) (*mediaproc.VisualExtract, error) {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
	}})
	res, err := f.session.CallTool(context.Background(), &mcp.CallToolParams{Meta: mcp.Meta{RemoteClientMeta: true}, Name: "search_by_image", Arguments: map[string]any{"data_base64": "YWJj"}})
	if err != nil || !res.IsError || strings.Contains(resultText(t, res), "mezzenger-vquery-") {
		t.Errorf("backend error exposed: %v %+v", err, res)
	}
}
