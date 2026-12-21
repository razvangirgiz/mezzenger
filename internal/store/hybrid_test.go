package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/embed"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestRomanianInflectionsAndDiminutives(t *testing.T) {
	forms := InflectionForms("Mariei")
	foundMaria := false
	for _, f := range forms {
		if f == "maria" {
			foundMaria = true
		}
	}
	if !foundMaria {
		t.Fatalf("InflectionForms(Mariei) = %v, want maria", forms)
	}

	dims := DiminutivesOf("alexandru")
	foundAlex := false
	for _, d := range dims {
		if d == "alex" {
			foundAlex = true
		}
	}
	if !foundAlex {
		t.Fatalf("DiminutivesOf(alexandru) = %v, want alex", dims)
	}

	st := openTestStore(t)
	ctx := context.Background()
	if err := st.UpsertContact(ctx, "c1", "Maria Ionescu"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertContact(ctx, "c2", "Alexandru Popescu"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, Chat{ID: "c1", Kind: "individual", Name: "Maria Ionescu", LastActivity: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, Chat{ID: "c2", Kind: "individual", Name: "Alexandru Popescu", LastActivity: 2000}); err != nil {
		t.Fatal(err)
	}

	got, err := st.FindContacts(ctx, "Mariei", 10)
	if err != nil || len(got) == 0 || got[0].ID != "c1" {
		t.Fatalf("FindContacts(Mariei) = %+v, err=%v", got, err)
	}
	got, err = st.FindContacts(ctx, "Alex", 10)
	if err != nil || len(got) == 0 || got[0].ID != "c2" {
		t.Fatalf("FindContacts(Alex) = %+v, err=%v", got, err)
	}
}

func TestMediaTextSchemaSearchAndUnsend(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).UnixMilli()

	if err := st.UpsertContact(ctx, "c1", "Elena Vasilescu"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, Chat{ID: "c1", Kind: "individual", Name: "Elena Vasilescu", LastActivity: base + 5000}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []Message{
		{ChatID: "c1", ID: "img1", SenderID: "c1", TS: base + 1000, Text: "", Kind: "media"},
		{ChatID: "c1", ID: "pdf1", SenderID: "c1", TS: base + 2000, Text: "atasat contract", Kind: "media"},
		{ChatID: "c1", ID: "aud1", SenderID: "c1", TS: base + 3000, Text: "", Kind: "media"},
	}); err != nil {
		t.Fatal(err)
	}

	// Build initial embedding for pdf1 before setting empty OCR text.
	emb := embed.Hash()
	if _, _, err := st.IndexEmbeddingsBatch(ctx, emb, 10); err != nil {
		t.Fatal(err)
	}
	indexedBefore, pendingBefore, err := st.EmbeddingCounts(ctx, emb.Name())
	if err != nil || indexedBefore != 1 || pendingBefore != 0 {
		t.Fatalf("initial embeddings: indexed=%d pending=%d err=%v", indexedBefore, pendingBefore, err)
	}

	// Empty media text must NOT drop existing embedding.
	changed, err := st.SetMediaText(ctx, "c1", "pdf1", MediaTextOCR, "", "")
	if err != nil || changed {
		t.Fatalf("empty media text: changed=%v err=%v", changed, err)
	}
	indexedAfterEmpty, pendingAfterEmpty, _ := st.EmbeddingCounts(ctx, emb.Name())
	if indexedAfterEmpty != 1 || pendingAfterEmpty != 0 {
		t.Fatalf("empty media text invalidated embedding: indexed=%d pending=%d", indexedAfterEmpty, pendingAfterEmpty)
	}

	// Non-empty OCR, doc, and transcript text become searchable and queue embedding refresh.
	if changed, err := st.SetMediaText(ctx, "c1", "img1", MediaTextOCR, "Factura seria AB 48291 pentru vaccin antirabic", ""); err != nil || !changed {
		t.Fatalf("set ocr: changed=%v err=%v", changed, err)
	}
	if changed, err := st.SetMediaText(ctx, "c1", "pdf1", MediaTextDoc, "Contract de adoptie caine microcip 642099001122", ""); err != nil || !changed {
		t.Fatalf("set doc: changed=%v err=%v", changed, err)
	}
	if changed, err := st.SetMediaText(ctx, "c1", "aud1", MediaTextTranscript, "Ajungem vineri seara cu duba la Cluj", ""); err != nil || !changed {
		t.Fatalf("set transcript: changed=%v err=%v", changed, err)
	}

	for _, tc := range []struct {
		query  string
		wantID string
	}{
		{"antirabic", "img1"},
		{"642099001122", "pdf1"},
		{"duba Cluj", "aud1"},
	} {
		hits, err := st.Search(ctx, SearchQuery{Text: tc.query, Limit: 10})
		if err != nil {
			t.Fatalf("Search(%q): %v", tc.query, err)
		}
		if len(hits) != 1 || hits[0].ID != tc.wantID {
			t.Fatalf("Search(%q) = %+v, want %s", tc.query, hits, tc.wantID)
		}
	}

	// Embedding batch picks up all 3 media-text messages.
	n, caughtUp, err := st.IndexEmbeddingsBatch(ctx, emb, 10)
	if err != nil || n != 3 || !caughtUp {
		t.Fatalf("IndexEmbeddingsBatch: n=%d caughtUp=%v err=%v", n, caughtUp, err)
	}
	res, err := st.SemanticSearch(ctx, emb, SemanticQuery{Text: "vaccin antirabic factura", Limit: 5, MinScore: 0.1})
	if err != nil || len(res.Matches) == 0 || res.Matches[0].ID != "img1" {
		t.Fatalf("SemanticSearch over OCR text: %+v err=%v", res.Matches, err)
	}

	// Unsending img1 wipes its media_text row so it no longer matches searches.
	if err := st.UnsendMessage(ctx, "c1", "img1", base+9000); err != nil {
		t.Fatal(err)
	}
	mt, err := st.MediaTextForMessage(ctx, "c1", "img1")
	if err != nil || !mt.Empty() {
		t.Fatalf("after unsend media text = %+v, err=%v", mt, err)
	}
	hits, err := st.Search(ctx, SearchQuery{Text: "antirabic", Limit: 10})
	if err != nil || len(hits) != 0 {
		t.Fatalf("unsent OCR still matched: %+v err=%v", hits, err)
	}

	// Additive schema rule: user_version must stay at CurrentSchemaVersion.
	ver, err := st.SchemaVersion(ctx)
	if err != nil || ver != CurrentSchemaVersion {
		t.Fatalf("schema version = %d, want %d (err=%v)", ver, CurrentSchemaVersion, err)
	}
}

func TestHybridSearchContextAndTagRules(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC).UnixMilli()

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.UpsertContact(ctx, "ana", "Ana Marin"))
	must(st.UpsertContact(ctx, "priv", "Secret Contact"))
	must(st.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", Name: "Ana Marin", LastActivity: base + 10000}))
	must(st.UpsertChat(ctx, Chat{ID: "priv", Kind: "individual", Name: "Secret Contact", LastActivity: base + 10000}))
	must(st.UpsertChat(ctx, Chat{ID: "noisy", Kind: "group", Name: "Grup Oferte", LastActivity: base + 10000}))

	if _, err := st.SetContactTag(ctx, "priv", "private"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetChatLabel(ctx, "noisy", "no-catchup"); err != nil {
		t.Fatal(err)
	}

	must(st.UpsertMessages(ctx, []Message{
		{ChatID: "ana", ID: "m1", SenderID: "ana", TS: base + 1000, Text: "Salut, ce faci?", Kind: "text"},
		{ChatID: "ana", ID: "m2", SenderID: "ana", TS: base + 2000, Text: "Avem vaccinul polivalent programat luni", Kind: "text"},
		{ChatID: "ana", ID: "m3", SenderID: "me", FromMe: true, TS: base + 3000, Text: "Super, ne vedem la cabinet", Kind: "text"},
		{ChatID: "ana", ID: "m4", SenderID: "ana", TS: base + 4000, Text: "Am schimbat programarea pentru vaccinul polivalent pe marti", Kind: "text"},
		{ChatID: "noisy", ID: "n1", SenderID: "ana", TS: base + 5000, Text: "Oferta vaccinul polivalent reducere", Kind: "text"},
	}))

	rules, err := st.TagChatRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !rules.PrivateChats["priv"] || !rules.NoCatchupChats["noisy"] {
		t.Fatalf("TagChatRules = %+v", rules)
	}

	emb := embed.Hash()
	_, _, err = st.IndexEmbeddingsBatch(ctx, emb, 20)
	if err != nil {
		t.Fatal(err)
	}
	hres, err := st.HybridSearch(ctx, emb, HybridQuery{
		Text:           "vaccinul polivalent",
		ExcludeChatIDs: rules.NoCatchupChats,
		Limit:          10,
		MinSimilarity:  0.1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if hres.ExcludedLexical == 0 {
		t.Fatalf("expected #no-catchup hit to be tracked as excluded, got %+v", hres)
	}
	for _, h := range hres.Hits {
		if h.Message.ChatID == "noisy" {
			t.Fatalf("excluded chat leaked into HybridSearch hits: %+v", h)
		}
	}
	if len(hres.Hits) == 0 || !strings.Contains(hres.Hits[0].Message.Text, "polivalent") {
		t.Fatalf("unexpected top hybrid hit: %+v", hres.Hits)
	}

	around, err := st.MessagesAround(ctx, "ana", "m2", base+2000, 1, 1, 0, 0)
	if err != nil || len(around) != 3 || around[0].ID != "m1" || around[1].ID != "m2" || around[2].ID != "m3" {
		t.Fatalf("MessagesAround = %+v err=%v", around, err)
	}
	later, err := st.MessagesLater(ctx, "ana", base+2000, "m2", 10, 0, 0)
	if err != nil || len(later) != 2 || later[0].ID != "m4" || later[1].ID != "m3" {
		t.Fatalf("MessagesLater = %+v err=%v", later, err)
	}
}
