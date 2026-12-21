package mcpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func connectNamedClient(t *testing.T, srv *mcp.Server, clientName string) *mcp.ClientSession {
	t.Helper()
	t1, t2 := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: "1"}, nil)
	cs, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestAnswerFormatAutoDetection(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "auto.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "c1", Kind: "individual", Name: "Ioana Pop", LastActivity: testBase}); err != nil {
		t.Fatal(err)
	}

	srv := New(st, Options{Version: "test", Location: time.UTC, AnswerFormat: AnswerFormatAuto})

	for _, assistant := range []string{"hermes-agent", "antigravity", "claude-code", "Cursor"} {
		cs := connectNamedClient(t, srv, assistant)
		for tool, err := range cs.Tools(ctx, nil) {
			if err != nil {
				t.Fatal(err)
			}
			if tool.OutputSchema != nil {
				t.Fatalf("assistant %q received outputSchema on %s", assistant, tool.Name)
			}
		}
		res := call(t, cs, "list_chats", map[string]any{})
		if res.IsError {
			t.Fatalf("%s list_chats error: %s", assistant, resultText(t, res))
		}
		if res.StructuredContent != nil {
			t.Fatalf("assistant %q received duplicate structuredContent: %#v", assistant, res.StructuredContent)
		}
		if !strings.Contains(resultText(t, res), "Ioana Pop") {
			t.Fatalf("assistant %q missing text content: %s", assistant, resultText(t, res))
		}
	}

	// Programmatic client keeps both outputSchema and structuredContent.
	prog := connectNamedClient(t, srv, "acme-crm-sync")
	sawSchema := false
	for tool, err := range prog.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.OutputSchema != nil {
			sawSchema = true
		}
	}
	if !sawSchema {
		t.Fatal("programmatic client lost outputSchema in auto mode")
	}
	res := call(t, prog, "list_chats", map[string]any{})
	if res.StructuredContent == nil {
		t.Fatal("programmatic client lost structuredContent in auto mode")
	}
}

func TestUnifiedSearchContextLaterMultiChatAndTags(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.store.UpsertContact(ctx, "ana", "Ana Pop"))
	must(f.store.UpsertContact(ctx, "radu", "Radu Ionescu"))
	must(f.store.UpsertContact(ctx, "priv", "Elena Secret"))
	must(f.store.UpsertChat(ctx, store.Chat{ID: "ana", Kind: "individual", Name: "Ana Pop", LastActivity: testBase + 40*testMin}))
	must(f.store.UpsertChat(ctx, store.Chat{ID: "radu", Kind: "individual", Name: "Radu Ionescu", LastActivity: testBase + 40*testMin}))
	must(f.store.UpsertChat(ctx, store.Chat{ID: "priv", Kind: "individual", Name: "Elena Secret", LastActivity: testBase + 40*testMin}))
	must(f.store.UpsertChat(ctx, store.Chat{ID: "noisy", Kind: "group", Name: "Grup Reclame", LastActivity: testBase + 40*testMin}))

	if _, err := f.store.SetContactTag(ctx, "priv", "private"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetChatLabel(ctx, "noisy", "no-catchup"); err != nil {
		t.Fatal(err)
	}

	must(f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "a1", SenderID: "ana", TS: testBase + 1*testMin, Text: "Buna ziua", Kind: "text"},
		{ChatID: "ana", ID: "a2", SenderID: "ana", TS: testBase + 2*testMin, Text: "Transportul catelului spre Brasov costa 200 lei", Kind: "text"},
		{ChatID: "ana", ID: "a3", SenderID: "me", FromMe: true, TS: testBase + 3*testMin, Text: "Multumesc de info", Kind: "text"},
		{ChatID: "ana", ID: "a4", SenderID: "ana", TS: testBase + 10*testMin, Text: "Cu placere", Kind: "text"},
		{ChatID: "ana", ID: "a5", SenderID: "ana", TS: testBase + 20*testMin, Text: "Ne auzim maine", Kind: "text"},
		{ChatID: "ana", ID: "a6", SenderID: "ana", TS: testBase + 30*testMin, Text: "Update: transportul catelului spre Brasov s-a mutat pe joi", Kind: "text"},
		{ChatID: "radu", ID: "r1", SenderID: "radu", TS: testBase + 5*testMin, Text: "Am trimis factura seria XY99881 pentru transport", Kind: "text"},
		{ChatID: "priv", ID: "p1", SenderID: "priv", TS: testBase + 6*testMin, Text: "Transportul catelului spre Brasov privat", Kind: "text"},
		{ChatID: "noisy", ID: "n1", SenderID: "ana", TS: testBase + 7*testMin, Text: "Transportul catelului spre Brasov promotie", Kind: "text"},
	}))

	// 1. Broad hybrid search excludes #private and #no-catchup (naming omitted #no-catchup),
	// includes Nearby context and "Later in this chat, same subject".
	res := call(t, f.session, "search", map[string]any{"query": "cat costa transportul catelului spre Brasov"})
	if res.IsError {
		t.Fatalf("search: %s", resultText(t, res))
	}
	txt := resultText(t, res)
	if !strings.Contains(txt, "## Nearby context") {
		t.Fatalf("missing nearby context:\n%s", txt)
	}
	if !strings.Contains(txt, "Later in this chat, same subject:") || !strings.Contains(txt, "mutat pe joi") {
		t.Fatalf("missing later update on same subject:\n%s", txt)
	}
	if strings.Contains(txt, "Elena Secret") || strings.Contains(txt, "(id p1)") {
		t.Fatalf("#private leaked into broad search:\n%s", txt)
	}
	if !strings.Contains(txt, "1 match from #private") {
		t.Fatalf("missing #private omitted notice:\n%s", txt)
	}
	if !strings.Contains(txt, "Grup Reclame") || !strings.Contains(txt, "#no-catchup") {
		t.Fatalf("missing #no-catchup omitted notice naming chat:\n%s", txt)
	}

	// 2. Quoted literal or reference code triggers exact words mode automatically.
	res = call(t, f.session, "search", map[string]any{"query": "XY99881"})
	if res.IsError {
		t.Fatalf("code search: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["mode"] != "words" {
		t.Fatalf("code query mode = %v, want words", out["mode"])
	}
	if len(items(t, out, "matches")) != 1 {
		t.Fatalf("code matches = %#v", out["matches"])
	}

	// 3. Multi-chat array accepts mix of chat_id and contact name.
	res = call(t, f.session, "search", map[string]any{
		"query":   "transport",
		"chat_id": []string{"Ana Pop", "radu"},
	})
	if res.IsError {
		t.Fatalf("multi-chat search: %s", resultText(t, res))
	}
	seenChats := map[string]bool{}
	for _, raw := range items(t, structured(t, res), "matches") {
		seenChats[raw.(map[string]any)["chat_id"].(string)] = true
	}
	if !seenChats["ana"] || !seenChats["radu"] {
		t.Fatalf("multi-chat missed expected chats: %#v", seenChats)
	}
}

func TestReadMessagesAndGetMessageParity(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()

	// Set OCR text on m1 to verify read_messages and get_message surface it.
	if _, err := f.store.SetMediaText(ctx, "ana", "m1", store.MediaTextOCR, "Total de plata 450 RON", ""); err != nil {
		t.Fatal(err)
	}

	// read_messages accepts unambiguous contact name + until + full_text.
	until := time.UnixMilli(testBase + 12*testMin).UTC().Format(time.RFC3339)
	res := call(t, f.session, "read_messages", map[string]any{
		"chat_id":   "Ana Pop",
		"until":     until,
		"full_text": true,
	})
	if res.IsError {
		t.Fatalf("read_messages by name: %s", resultText(t, res))
	}
	txt := resultText(t, res)
	if !strings.Contains(txt, "450 RON") || strings.Contains(txt, "Mulțumesc!") {
		t.Fatalf("read_messages name/until/ocr:\n%s", txt)
	}

	// get_message without chat_id succeeds when message_id is unique and renders full OCR.
	res = call(t, f.session, "get_message", map[string]any{"message_id": "m1"})
	if res.IsError {
		t.Fatalf("get_message without chat_id: %s", resultText(t, res))
	}
	if !strings.Contains(resultText(t, res), "<<<ocr_text") || !strings.Contains(resultText(t, res), "450 RON") {
		t.Fatalf("get_message ocr output:\n%s", resultText(t, res))
	}

	// Duplicate message_id in another chat produces a clear disambiguation error when chat_id is omitted.
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "200", ID: "m1", SenderID: "mihai", TS: testBase + 20*testMin, Text: "dup id", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	amb := call(t, f.session, "get_message", map[string]any{"message_id": "m1"})
	if !amb.IsError || !strings.Contains(resultText(t, amb), "pass chat_id") {
		t.Fatalf("expected ambiguity error, got: %s", resultText(t, amb))
	}
}

func writeTestPNG(t *testing.T, dir, name string, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeTestDOCX(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(`<w:document><w:body><w:p><w:r><w:t>` + body + `</w:t></w:r></w:p></w:body></w:document>`))
	_ = zw.Close()
	_ = f.Close()
	return p
}

func TestGetMediaBatchDetailAndDocuments(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	dir := t.TempDir()

	imgPath := writeTestPNG(t, dir, "big.png", 1400, 900)
	docPath := writeTestDOCX(t, dir, "oferta.docx", "Oferta transport 320 EUR")
	voicePath := filepath.Join(dir, "voice.ogg")
	if err := os.WriteFile(voicePath, []byte("OggS"), 0o600); err != nil {
		t.Fatal(err)
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "img1", SenderID: "ana", TS: testBase + 25*testMin, Kind: "media"},
		{ChatID: "ana", ID: "doc1", SenderID: "ana", TS: testBase + 26*testMin, Kind: "media"},
		{ChatID: "ana", ID: "aud1", SenderID: "ana", TS: testBase + 27*testMin, Kind: "media"},
	}))
	must(f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "img1", Path: imgPath, Mime: "image/png", Filename: "big.png", Kind: "image", Size: 50000,
	}))
	must(f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "doc1", Path: docPath, Mime: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", Filename: "oferta.docx", Kind: "file", Size: 2048,
	}))
	must(f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "aud1", Path: voicePath, Mime: "audio/ogg", Filename: "voice.ogg", Kind: "voice", Size: 4,
	}))
	_, err := f.store.SetMediaText(ctx, "ana", "aud1", store.MediaTextTranscript, "Confirmam livrarea pe miercuri", "")
	must(err)

	// 1. Single image without chat_id -> resized JPEG view <= 1024px.
	res := call(t, f.session, "get_media", map[string]any{"message_id": "img1"})
	if res.IsError {
		t.Fatalf("get_media img1: %s", resultText(t, res))
	}
	if len(res.Content) != 2 {
		t.Fatalf("expected text + JPEG image content, got %d blocks", len(res.Content))
	}
	imgBlock, ok := res.Content[1].(*mcp.ImageContent)
	if !ok || imgBlock.MIMEType != "image/jpeg" {
		t.Fatalf("expected image/jpeg block, got %#v", res.Content[1])
	}
	view := structured(t, res)["view"].(map[string]any)
	if number(t, view, "width") != 1024 || number(t, view, "original_width") != 1400 {
		t.Fatalf("unexpected view meta: %#v", view)
	}

	// 2. Batch message_ids (image + docx + transcribed voice + missing id error isolation).
	batch := call(t, f.session, "get_media", map[string]any{
		"message_ids": []string{"img1", "doc1", "aud1", "missing-id"},
	})
	if batch.IsError {
		t.Fatalf("batch get_media: %s", resultText(t, batch))
	}
	txt := resultText(t, batch)
	if !strings.Contains(txt, "Oferta transport 320 EUR") || !strings.Contains(txt, "Confirmam livrarea pe miercuri") || !strings.Contains(txt, "not found") {
		t.Fatalf("batch text missing expected sections:\n%s", txt)
	}
	batchItems := items(t, structured(t, batch), "items")
	if len(batchItems) != 4 || batchItems[3].(map[string]any)["error"] == "" {
		t.Fatalf("batch items = %#v", batchItems)
	}

	// 3. detail='high' rejects >4 unique messages.
	tooMany := call(t, f.session, "get_media", map[string]any{
		"message_ids": []string{"a", "b", "c", "d", "e"},
		"detail":      "high",
	})
	if !tooMany.IsError || !strings.Contains(resultText(t, tooMany), "at most 4") {
		t.Fatalf("expected >4 high-detail error, got: %s", resultText(t, tooMany))
	}

	// 4. pages refused on multi-message batch.
	badPages := call(t, f.session, "get_media", map[string]any{
		"message_ids": []string{"doc1", "img1"},
		"pages":       "1",
	})
	if !badPages.IsError || !strings.Contains(resultText(t, badPages), "single document") {
		t.Fatalf("expected pages batch error, got: %s", resultText(t, badPages))
	}
}

func TestAliasesGetStatusFindContactGetGroupInfo(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	if _, err := f.store.SetContactTag(ctx, "ana", "adoptator"); err != nil {
		t.Fatal(err)
	}

	// get_status alias
	st := call(t, f.session, "get_status", map[string]any{})
	if st.IsError || !strings.Contains(resultText(t, st), "embeddings:") {
		t.Fatalf("get_status: %s", resultText(t, st))
	}

	// find_contact alias with tag filter and kind filter
	fc := call(t, f.session, "find_contact", map[string]any{"tag": "#adoptator"})
	if fc.IsError || !strings.Contains(resultText(t, fc), "Ana Pop") {
		t.Fatalf("find_contact by tag: %s", resultText(t, fc))
	}
	fg := call(t, f.session, "find_contact", map[string]any{"query": "transport", "kind": "group"})
	if fg.IsError || !strings.Contains(resultText(t, fg), "Transport") {
		t.Fatalf("find_contact group: %s", resultText(t, fg))
	}

	// get_group_info alias with group_id
	gi := call(t, f.session, "get_group_info", map[string]any{"group_id": "200"})
	if gi.IsError || !strings.Contains(resultText(t, gi), "Transport") {
		t.Fatalf("get_group_info: %s", resultText(t, gi))
	}
}
