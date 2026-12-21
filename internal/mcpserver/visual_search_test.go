package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/mediaproc"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestSearchByImageToolAndPrivacy(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for _, c := range []store.Chat{
		{ID: "marta", Kind: "individual", Name: "Marta Rescue"},
		{ID: "privchat", Kind: "individual", Name: "Secret Person"},
		{ID: "noisy", Kind: "group", Name: "Spam Group"},
	} {
		if err := st.UpsertChat(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	for _, ct := range []struct{ id, name string }{
		{"u_marta", "Marta Rescue"},
		{"u_priv", "Secret Person"},
	} {
		if err := st.UpsertContact(ctx, ct.id, ct.name); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = st.SetContactTag(ctx, "u_priv", "private")
	_, _ = st.SetChatLabel(ctx, "noisy", "no-catchup")

	msgs := []store.Message{
		{ChatID: "marta", ID: "m_before", SenderID: "u_marta", TS: testBase + 1*testMin, Text: "Juniper chip 000000000000123", Kind: "text"},
		{ChatID: "marta", ID: "m_photo", SenderID: "u_marta", TS: testBase + 2*testMin, Text: "", Kind: "media"},
		{ChatID: "marta", ID: "m_after", SenderID: "u_marta", TS: testBase + 3*testMin, Text: "Ridicat de la centru", Kind: "text"},
		{ChatID: "privchat", ID: "m_priv_ctx", SenderID: "u_priv", TS: testBase + 3*testMin + 30*1000, Text: "private context reply", Kind: "text"},
		{ChatID: "privchat", ID: "m_priv", SenderID: "u_priv", TS: testBase + 4*testMin, Text: "private photo", Kind: "media"},
		{ChatID: "noisy", ID: "m_nc", SenderID: "u_marta", TS: testBase + 5*testMin, Text: "no-catchup photo", Kind: "media"},
	}
	if err := st.UpsertMessages(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	for _, a := range []store.Attachment{
		{ChatID: "marta", MessageID: "m_photo", Ordinal: 0, Path: "/tmp/juniper.jpg", Mime: "image/jpeg", Filename: "juniper.jpg", Kind: "image"},
		{ChatID: "privchat", MessageID: "m_priv", Ordinal: 0, Path: "/tmp/priv.jpg", Mime: "image/jpeg", Filename: "priv.jpg", Kind: "image"},
		{ChatID: "noisy", MessageID: "m_nc", Ordinal: 0, Path: "/tmp/nc.jpg", Mime: "image/jpeg", Filename: "nc.jpg", Kind: "image"},
	} {
		if err := st.UpsertAttachment(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	vec := make([]byte, 16)
	vec[0] = 127
	const model = "apple-vision-fp2"
	if err := st.SetVisualIndexBatch(ctx, []store.VisualFeature{
		{ChatID: "marta", MessageID: "m_photo", Ordinal: 0, Model: model, DHash: "aabbccddeeff0011", Dims: 16, FullVec: vec, AnimalVec: vec},
		{ChatID: "privchat", MessageID: "m_priv", Ordinal: 0, Model: model, DHash: "aabbccddeeff0011", Dims: 16, FullVec: vec, AnimalVec: vec},
		{ChatID: "noisy", MessageID: "m_nc", Ordinal: 0, Model: model, DHash: "aabbccddeeff0011", Dims: 16, FullVec: vec, AnimalVec: vec},
	}); err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	queryFile := filepath.Join(tmpDir, "query.jpg")
	minimalJPEG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xFF, 0xD9}
	if err := os.WriteFile(queryFile, minimalJPEG, 0o600); err != nil {
		t.Fatal(err)
	}
	nonImageFile := filepath.Join(tmpDir, "secret.txt")
	if err := os.WriteFile(nonImageFile, []byte("SECRET_TOKEN=12345"), 0o600); err != nil {
		t.Fatal(err)
	}

	stubExtract := func(_ context.Context, _, _ string) (*mediaproc.VisualExtract, error) {
		return &mediaproc.VisualExtract{
			OK:          true,
			Model:       model,
			Dims:        16,
			DHash:       "aabbccddeeff0011",
			DHashRot:    []string{"aabbccddeeff0011"},
			FullVec:     vec,
			AnimalVec:   vec,
			AnimalLabel: "Dog",
			AnimalConf:  0.98,
		}, nil
	}

	srv := New(st, Options{AnswerFormat: AnswerFormatFull, VisualExtractor: stubExtract})
	t1, t2 := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// 1. Broad search by file_path: returns Marta's match with context; omits #private and #no-catchup with counts.
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_by_image",
		Arguments: map[string]any{"file_path": queryFile},
	})
	if err != nil || res.IsError {
		t.Fatalf("search_by_image failed: err=%v res=%+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out visualSearchOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Count != 1 || out.Matches[0].Message.ID != "m_photo" || out.Matches[0].MatchKind != "exact" {
		t.Fatalf("unexpected matches: %+v", out)
	}
	if out.PrivateOmitted != 1 || out.NoCatchupOmitted != 1 {
		t.Fatalf("expected 1 private and 1 no-catchup omitted, got %+v", out)
	}
	if len(out.Contexts) != 1 || len(out.Contexts[0].Messages) != 3 {
		t.Fatalf("expected 3 context messages around m_photo, got %+v", out.Contexts)
	}
	if !strings.Contains(out.Contexts[0].Messages[0].Text, "000000000000123") {
		t.Fatalf("context missing chip message: %+v", out.Contexts[0].Messages)
	}

	// 2. Scoped search by data_base64 targeting #private chat explicitly succeeds AND keeps #private contact's nearby context.
	b64Res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "search_by_image",
		Arguments: map[string]any{
			"data_base64": "data:image/jpeg;base64," + base64.RawURLEncoding.EncodeToString(minimalJPEG),
			"chat_id":     "privchat",
		},
	})
	if err != nil || b64Res.IsError {
		t.Fatalf("scoped data_base64 search failed: err=%v res=%+v", err, b64Res)
	}
	raw, _ = json.Marshal(b64Res.StructuredContent)
	var privOut visualSearchOutput
	_ = json.Unmarshal(raw, &privOut)
	if privOut.Count != 1 || privOut.Matches[0].Message.ID != "m_priv" {
		t.Fatalf("expected m_priv in scoped search, got %+v", privOut)
	}
	if len(privOut.Contexts) != 1 || len(privOut.Contexts[0].Messages) != 2 {
		t.Fatalf("expected scoped #private search to keep private contact context, got %+v", privOut.Contexts)
	}

	// 2b. Remote client (_meta mezzenger/remote_client=true) is refused file_path but allowed data_base64.
	remoteFileRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Meta:      mcp.Meta{RemoteClientMeta: true},
		Name:      "search_by_image",
		Arguments: map[string]any{"file_path": queryFile},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !remoteFileRes.IsError || !strings.Contains(remoteFileRes.Content[0].(*mcp.TextContent).Text, "remote") {
		t.Fatalf("expected remote file_path refusal, got %+v", remoteFileRes)
	}
	remoteB64Res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Meta:      mcp.Meta{RemoteClientMeta: true},
		Name:      "search_by_image",
		Arguments: map[string]any{"data_base64": base64.StdEncoding.EncodeToString(minimalJPEG)},
	})
	if err != nil || remoteB64Res.IsError {
		t.Fatalf("expected remote data_base64 to succeed, got err=%v res=%+v", err, remoteB64Res)
	}

	// 2c. Relative path, non-image text file, and oversized data_base64 are rejected cleanly.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"relative", map[string]any{"file_path": "relative.jpg"}},
		{"non_image", map[string]any{"file_path": nonImageFile}},
		{"oversized_b64", map[string]any{"data_base64": strings.Repeat("A", maxVisualQueryInlineEncodedBytes+16)}},
	} {
		r, cerr := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_by_image", Arguments: tc.args})
		if cerr != nil {
			t.Fatalf("%s: %v", tc.name, cerr)
		}
		if !r.IsError {
			t.Fatalf("%s: expected error, got %+v", tc.name, r)
		}
	}

	// 3. archive_overview / get_status reports visual index counts.
	statusRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_status",
		Arguments: map[string]any{},
	})
	if err != nil || statusRes.IsError {
		t.Fatalf("get_status failed: err=%v res=%+v", err, statusRes)
	}
	txt := statusRes.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(txt, "visual:") || !strings.Contains(txt, "3 indexed") {
		t.Fatalf("get_status missing visual summary: %s", txt)
	}

	// 4. Invalid arguments rejected cleanly.
	badRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_by_image",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !badRes.IsError {
		t.Fatal("expected error when neither file_path nor data_base64 passed")
	}
}
