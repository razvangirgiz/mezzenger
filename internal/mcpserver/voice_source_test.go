package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

type voiceSourceModel struct{}

func (voiceSourceModel) Name() string { return "synthetic-voice" }
func (voiceSourceModel) Dims() int    { return 2 }
func (voiceSourceModel) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		switch {
		case strings.Contains(text, "averse"):
			out[i] = []float32{0.6, 0.8}
		case strings.Contains(text, "papier"):
			out[i] = []float32{0.35, 0.937}
		case strings.Contains(text, "clouds"):
			out[i] = []float32{0.68, 0.733}
		default:
			out[i] = []float32{1, 0}
		}
	}
	return out, nil
}

func TestVoiceSourceBeyondGlobalWindow(t *testing.T) {
	model := voiceSourceModel{}
	f := newFixtureWithOptions(t, Options{Embedder: model})
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"111", "222", "333", "444", "555"} {
		must(f.store.UpsertChat(ctx, store.Chat{ID: id, Kind: "group", Name: "Club " + id}))
	}
	must(f.store.UpsertContact(ctx, "818", "Member"))
	must(f.store.UpsertContact(ctx, "819", "Other"))
	_, err := f.store.SetContactTag(ctx, "819", "private")
	must(err)
	for chat, label := range map[string]string{"222": "no-catchup", "333": "private", "111": "team"} {
		_, err = f.store.SetChatLabel(ctx, chat, label)
		must(err)
	}
	msgs := []store.Message{
		{ChatID: "111", ID: "allowed", SenderID: "818", TS: testBase, Kind: "media"},
		{ChatID: "111", ID: "hidden", SenderID: "819", TS: testBase + testMin, Kind: "media"},
		{ChatID: "222", ID: "muted", SenderID: "818", TS: testBase, Kind: "media"},
		{ChatID: "333", ID: "private", SenderID: "818", TS: testBase, Kind: "media"},
		{ChatID: "444", ID: "weak", SenderID: "818", TS: testBase, Kind: "media"},
	}
	// More near matches than the expanded semantic window for a broad search.
	for i := 0; i < 220; i++ {
		msgs = append(msgs, store.Message{ChatID: "555", ID: fmt.Sprint(i), SenderID: "818", TS: testBase + int64(i), Kind: "text", Text: "clouds"})
	}
	must(f.store.UpsertMessages(ctx, msgs))
	for _, m := range msgs[:5] {
		body := "averse " + m.ID
		if m.ID == "weak" {
			body = "papier"
		}
		_, err = f.store.SetMediaText(ctx, m.ChatID, m.ID, store.MediaTextTranscript, body, "")
		must(err)
	}
	_, _, err = f.store.IndexEmbeddingsBatch(ctx, model, len(msgs))
	must(err)
	for _, tc := range []struct {
		name string
		args map[string]any
		want bool
	}{
		{"broad", map[string]any{}, true},
		{"tag and author", map[string]any{"tag": "team", "from": "818"}, true},
		{"start", map[string]any{"since": time.UnixMilli(testBase + testMin).UTC().Format(time.RFC3339)}, false},
		{"end", map[string]any{"until": time.UnixMilli(testBase).UTC().Format(time.RFC3339)}, false},
		{"author", map[string]any{"from": "me"}, false},
		{"meaning floor", map[string]any{"chat_id": "444"}, false},
		{"literal search", map[string]any{"match": "words"}, false},
		{"ordinary question", map[string]any{"query": "Ce se aude despre ploaie?"}, false},
	} {
		if tc.args["query"] == nil {
			tc.args["query"] = "Ce se aude în mesajul vocal despre ploaie?"
		}
		tc.args["limit"] = 1
		res := call(t, f.session, "search", tc.args)
		all := fmt.Sprint(structured(t, res)) + resultText(t, res)
		if res.IsError || strings.Contains(all, "(id allowed)") != tc.want ||
			(tc.want && len(items(t, structured(t, res), "matches")) != 1) ||
			strings.Contains(all, "averse hidden") || strings.Contains(all, "averse private") ||
			strings.Contains(all, "averse muted") || strings.Contains(all, "papier") {
			t.Errorf("%s: %s", tc.name, all)
		}
	}
}

func TestVoiceSourceFallback(t *testing.T) {
	for _, opts := range []Options{{}, {EmbeddingsDisabled: true}, {Embedder: brokenEmbedder{}}} {
		f := newFixtureWithOptions(t, opts)
		ctx := context.Background()
		if err := f.store.UpsertMessages(ctx, []store.Message{{ChatID: "111", ID: "sound", TS: testBase, Kind: "media"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.SetMediaText(ctx, "111", "sound", store.MediaTextTranscript, "Umbrele pentru ploaie", ""); err != nil {
			t.Fatal(err)
		}
		// Without embeddings a long query still requires two subject
		// terms. The source hint alone must not admit an unrelated result.
		for _, tc := range []struct {
			query string
			want  bool
		}{
			{"Ce se aude în mesajul vocal despre umbrele pentru ploaie?", true},
			{"Ce se aude în mesajul vocal despre viori?", false},
		} {
			res := call(t, f.session, "search", map[string]any{"query": tc.query, "limit": 1})
			if res.IsError || strings.Contains(resultText(t, res), "(id sound)") != tc.want {
				t.Errorf("unexpected lexical fallback: %s", resultText(t, res))
			}
		}
	}
}
