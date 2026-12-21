package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestUnifiedMultilingualSearch(t *testing.T) {
	for _, opts := range []Options{{}, {EmbeddingsDisabled: true}, {Embedder: brokenEmbedder{}}} {
		f := newFixtureWithOptions(t, opts)
		ctx := context.Background()
		if err := f.store.UpsertMessages(ctx, []store.Message{
			{ChatID: "one", ID: "first", TS: testBase, Text: "La valise? Je l’ai laissée à la réception.", Kind: "text"},
			{ChatID: "one", ID: "next", TS: testBase + testMin, Text: "Super!", Kind: "text"},
			{ChatID: "two", ID: "recent", TS: testBase + testMin, Text: "I saw your suitcase at the airport in Italy.", Kind: "text"},
		}); err != nil {
			t.Fatal(err)
		}
		for _, include := range []bool{false, true} {
			r := call(t, f.session, "search", map[string]any{"query": "UNDE AM LASAT VALIZA IN ITALIA?", "limit": 1, "include_context": include})
			if r.IsError || !strings.Contains(resultText(t, r), "(id first)") {
				t.Fatalf("want translated answer; got %s", resultText(t, r))
			}
			if !include && strings.Contains(resultText(t, r), "Nearby context") {
				t.Fatal("include_context=false rendered nearby messages")
			}
		}
	}
}

func TestUnifiedSearchPrivacyAndFilters(t *testing.T) {
	f := newFixtureWithOptions(t, Options{EmbeddingsDisabled: true})
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"hidden", "member", "other"} {
		must(f.store.UpsertContact(ctx, id, id))
	}
	// The private sender only participates in a group, without a direct chat.
	if _, err := f.store.SetContactTag(ctx, "hidden", "private"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"group", "ads", "outside"} {
		must(f.store.UpsertChat(ctx, store.Chat{ID: id, Kind: "group", Name: id}))
	}
	if _, err := f.store.SetChatLabel(ctx, "ads", "no-catchup"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetChatLabel(ctx, "group", "team"); err != nil {
		t.Fatal(err)
	}
	msgs := []store.Message{
		{ChatID: "group", ID: "earlier", SenderID: "member", Text: "paid invoice outside range"},
		{ChatID: "group", ID: "good", SenderID: "member", Text: "paid invoice marker"},
		{ChatID: "group", ID: "hidden", SenderID: "hidden", Text: "paid invoice SECRET"},
		{ChatID: "group", ID: "other", SenderID: "other", Text: "paid invoice other"},
		{ChatID: "group", ID: "intent", SenderID: "member", Text: "paid invoice unsubscribe"},
		{ChatID: "group", ID: "later", SenderID: "hidden", Text: "paid invoice marker SECRET"},
		{ChatID: "group", ID: "outside", SenderID: "member", Text: "paid invoice outside range"},
		{ChatID: "ads", ID: "ad", SenderID: "member", Text: "paid invoice ADVERT"},
		{ChatID: "outside", ID: "othergroup", SenderID: "member", Text: "paid invoice other group"},
	}
	for i := range msgs {
		msgs[i].TS = testBase + int64(i)*testMin
		msgs[i].Kind = "text"
	}
	must(f.store.UpsertMessages(ctx, msgs))
	if _, err := f.store.SetMediaText(ctx, "group", "hidden", store.MediaTextOCR, "SECRET OCR", ""); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"auto", "words"} {
		r := call(t, f.session, "search", map[string]any{"query": "paid invoice", "match": mode})
		txt := fmt.Sprint(structured(t, r)) + resultText(t, r)
		if r.IsError || !strings.Contains(txt, "(id good)") || strings.Contains(txt, "SECRET") || strings.Contains(txt, "ADVERT") {
			t.Errorf("privacy failure (%s): %s", mode, resultText(t, r))
		}
		r = call(t, f.session, "search", map[string]any{
			"query": "paid invoice", "match": mode, "tag": "team", "from": "member",
			"intent": "price_question", "since": "2026-10-20T09:01:00Z", "until": "2026-10-20T09:06:00Z",
		})
		txt = resultText(t, r)
		if r.IsError || !strings.Contains(txt, "(id good)") || len(items(t, structured(t, r), "matches")) != 1 ||
			strings.Contains(txt, "SECRET") || strings.Contains(txt, "other") || strings.Contains(txt, "unsubscribe") || strings.Contains(txt, "outside range") {
			t.Errorf("filter failure (%s): %s", mode, txt)
		}
		r = call(t, f.session, "search", map[string]any{"query": "paid invoice", "match": mode, "from": "hidden"})
		if r.IsError || !strings.Contains(resultText(t, r), "(id hidden)") {
			t.Errorf("explicit sender search failed (%s): %s", mode, resultText(t, r))
		}
	}
}

func TestUnifiedSearchLiteralIsolation(t *testing.T) {
	f := newFixture(t)
	if err := f.store.UpsertMessages(context.Background(), []store.Message{
		{ChatID: "chat", ID: "exact", TS: testBase, Text: "blue ticket XY-8452", Kind: "text"},
		{ChatID: "chat", ID: "partial", TS: testBase + 1, Text: "ticket in blue XY-8453", Kind: "text"},
		{ChatID: "chat", ID: "translated", TS: testBase + 2, Text: "billet bleu", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, mode string }{
		{"XY-8452", "auto"}, {"XY-8452", "words"}, {"«blue ticket»", "auto"}, {"\"blue ticket\"", "auto"}, {"„blue ticket”", "auto"},
	} {
		r := call(t, f.session, "search", map[string]any{"query": tc.query, "match": tc.mode, "include_context": false})
		out := structured(t, r)
		if r.IsError || out["mode"] != "words" || len(items(t, out, "matches")) != 1 || !strings.Contains(resultText(t, r), "(id exact)") {
			t.Errorf("literal %q: %s", tc.query, resultText(t, r))
		}
	}
	r := call(t, f.session, "search", map[string]any{"query": "ticket", "match": "words", "include_context": false})
	if got := items(t, structured(t, r), "matches"); len(got) != 2 || strings.Contains(resultText(t, r), "billet") {
		t.Errorf("match=words expanded: %s", resultText(t, r))
	}
}

func TestHybridVisibilityBeforeCandidateLimit(t *testing.T) {
	ctx := context.Background()
	f := newFixtureWithOptions(t, Options{EmbeddingsDisabled: true})
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "mix", Kind: "group", Name: "Club"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertContact(ctx, "hidden", "Hidden"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetContactTag(ctx, "hidden", "private"); err != nil {
		t.Fatal(err)
	}
	msgs := []store.Message{{ChatID: "mix", SenderID: "member", ID: "open", TS: testBase, Text: "telecabina publica", Kind: "text"}}
	for i := 1; i <= 500; i++ {
		msgs = append(msgs, store.Message{ChatID: "mix", SenderID: "hidden", ID: fmt.Sprint(i), TS: testBase + int64(i), Text: "telecabina ascunsa", Kind: "text"})
	}
	if err := f.store.UpsertMessages(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"query": "telecabina", "match": "hybrid", "limit": 1, "include_context": false}
	r := call(t, f.session, "search", args)
	if txt := resultText(t, r); r.IsError || !strings.Contains(txt, "telecabina publica") || strings.Contains(txt, "ascunsa") {
		t.Errorf("ordinary search lost public evidence: %s", txt)
	}
	srv, err := NewArchiveReader(f.path, "test")
	if err != nil {
		t.Fatal(err)
	}
	r = call(t, connectNamedClient(t, srv, "codex"), "search", args)
	if txt := resultText(t, r); r.IsError || !strings.Contains(txt, "telecabina publica") || strings.Contains(txt, "ascunsa") {
		t.Errorf("archive lost public evidence: %s", txt)
	}
}
