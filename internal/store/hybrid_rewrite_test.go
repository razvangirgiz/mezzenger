package store

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/embed"
)

func TestHybridReformulation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	messages := []Message{
		{ID: "bike", Text: "J’ai déposé le vélo chez le concierge."},
		{ID: "receipt", Text: "I sent the receipt by email."},
		{ID: "keys", Text: "Am ridicat cheile de la recepție."},
		{ID: "letter", Text: "The contract was signed on Friday."},
		{ID: "cab", Text: "The cab is waiting outside."},
		{ID: "payment", Kind: "media"},
		{ID: "meeting", Text: "Rendez-vous avec le vélo à la gare en Belgique."},
		{ID: "other", Text: "Am trimis o felicitare în Belgia."},
		{ID: "near", Text: "I printed the receipt for the cabinet."},
		{ID: "wrong-action", Text: "I sent you the keys."},
		{ID: "wrong-object", Text: "Am semnat scrisoarea."},
		{ID: "substring", Text: "Elle attend le facteur avec sa carte."},
	}
	for i := range messages {
		messages[i].TS = int64(i + 1)
		messages[i].ChatID = "test"
		if messages[i].Kind == "" {
			messages[i].Kind = "text"
		}
	}
	if err := st.UpsertMessages(ctx, messages); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetMediaText(ctx, "test", "payment", MediaTextTranscript, "La facture est payée.", ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, want string }{
		{"Îți amintești unde am lăsat bicicleta în Belgia?", "bike"},
		{"OU AI-JE LAISSE MON VELO EN BELGIQUE ?", "bike"},
		{"Where did I drop off the bike?", "bike"},
		{"cine a trimis chitanța?", "receipt"},
		{"Qui a récupéré les clés ?", "keys"},
		{"picked up keys", "keys"},
		{"cine a semnat contractul", "letter"},
		{"taxi", "cab"},
		{"paid invoice", "payment"},
		{"Când a fost plătită factura?", "payment"},
		{"car", ""},
	} {
		for _, emb := range []embed.Embedder{nil, embed.Hash()} {
			if tc.want == "" && emb != nil {
				continue // A semantic match is permitted even without word overlap.
			}
			got, err := st.HybridSearch(ctx, emb, HybridQuery{Text: tc.query, Limit: 1, MinSimilarity: .2})
			if err != nil {
				t.Fatal(err)
			}
			top := ""
			if len(got.Hits) > 0 {
				top = got.Hits[0].Message.ID
			}
			if top != tc.want {
				t.Errorf("%q (semantic=%v) got %q, want %q", tc.query, got.Semantic, top, tc.want)
			}
		}
	}
}

// A model that strongly favors recent, topically similar messages over the
// answer. The rewrite must work even outside both per-term and vector windows.
type biasedModel struct{ calls int }

func (b *biasedModel) Name() string { return "synthetic" }
func (b *biasedModel) Dims() int    { return 2 }
func (b *biasedModel) Embed(_ context.Context, texts []string) ([][]float32, error) {
	b.calls++
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = []float32{1, 0}
		if strings.Contains(text, "notaire") {
			out[i] = []float32{0, 1}
		}
	}
	return out, nil
}

func TestHybridActionObjectBeyondCutoff(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	msgs := []Message{{ChatID: "thread", ID: "answer", TS: 1, Text: "Le passeport a été déposé chez le notaire.", Kind: "text"}}
	for i := range 140 {
		body := "Le passeport est en Espagne"
		if i%2 == 0 {
			body = "J’ai déposé le colis en Espagne"
		}
		msgs = append(msgs, Message{ChatID: "thread", ID: fmt.Sprint(i), TS: int64(i + 2), Text: body, Kind: "text"})
	}
	if err := st.UpsertMessages(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	model := &biasedModel{}
	if _, _, err := st.IndexEmbeddingsBatch(ctx, model, len(msgs)); err != nil {
		t.Fatal(err)
	}
	model.calls = 0
	for range 2 {
		res, err := st.HybridSearch(ctx, model, HybridQuery{
			Text: "Where was my passport left in Spain?", MinSimilarity: .3, Limit: 3,
			LexicalCandidates: 20, SemanticCandidates: 20,
		})
		if err != nil || len(res.Hits) == 0 || res.Hits[0].Message.ID != "answer" {
			t.Fatalf("want answer first, got %+v, err=%v", res.Hits, err)
		}
	}
	if model.calls != 1 {
		t.Fatalf("query embedding calls = %d, want 1", model.calls)
	}
}

func TestHybridNounCompoundsDoNotInventActions(t *testing.T) {
	for _, q := range []string{"Who is on the drop list for the van?", "Can I take the car to the park entrance?", "Où est la gare pour la voiture ?"} {
		if plan := rewriteHybrid(q); plan.verb != "" {
			t.Errorf("%q incorrectly inferred action %q", q, plan.verb)
		}
	}
	for _, q := range []string{"Where did you drop off the keys?", "How do I park the car?", "Où ai-je garé la voiture ?"} {
		if plan := rewriteHybrid(q); plan.verb == "" {
			t.Errorf("%q missing action", q)
		}
	}
}

func TestWherePrefersObservedStateOverAParkingRequest(t *testing.T) {
	plan := rewriteHybrid("Where was the bicycle left?")
	actual := plan.evidence(NameWords("I will collect the bicycle parked behind the library"))
	possible := plan.evidence(NameWords("Can I leave the bicycle at the café?"))
	if plan.bonus(actual) <= plan.bonus(possible) {
		t.Fatalf("actual and proposed location not distinguished: %#v %#v", actual, possible)
	}
}

func TestWhoRanksNamedAnswerAboveBackgroundAction(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	err := st.UpsertMessages(ctx, []Message{
		{ID: "person", ChatID: "travel", Text: "C'est Lucie qui va vous accueillir.", Kind: "text", TS: 1},
		{ID: "location", ChatID: "travel", Text: "I left the bike by the hotel.", Kind: "text", TS: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := st.HybridSearch(ctx, nil, HybridQuery{Text: "Cine o să mă întâmpine când am lăsat bicicleta la hotel?", Limit: 2})
	if err != nil || len(hits.Hits) == 0 || hits.Hits[0].Message.ID != "person" {
		t.Fatalf("expected the named reply, got %+v (%v)", hits.Hits, err)
	}
}

func TestRequestedMediaMustContainTopic(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.UpsertMessages(ctx, []Message{
		{ChatID: "test", ID: "shelf", TS: 1, Kind: "media"},
		{ChatID: "test", ID: "soup", TS: 2, Kind: "media", Text: "Magazin de jucării"},
		{ChatID: "test", ID: "ask", TS: 3, Kind: "text", Text: "Magazin de jucării din fotografie?"},
	}); err != nil {
		t.Fatal(err)
	}
	for id, text := range map[string]string{"shelf": "FOREST TOYS / Main store / Unit 501", "soup": "Soup of the day"} {
		if _, err := st.SetMediaText(ctx, "test", id, MediaTextOCR, text, ""); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.HybridSearch(ctx, nil, HybridQuery{Text: "Magazin de jucării din fotografie?", Limit: 3})
	if err != nil || len(got.Hits) == 0 || got.Hits[0].Message.ID != "shelf" {
		t.Fatalf("expected the matching OCR, got %+v, error %v", got.Hits, err)
	}
}

func TestMediaBonusRespectsRequestedSource(t *testing.T) {
	for _, tc := range []struct {
		query              string
		positive, negative MediaText
	}{
		{"photo of a receipt", MediaText{OCR: "bonul de azi"}, MediaText{Transcript: "receipt"}},
		{"factura din mesajul vocal", MediaText{Transcript: "New invoices"}, MediaText{OCR: "factura"}},
		{"document avec le contrat", MediaText{Doc: "the agreement"}, MediaText{Doc: "document"}},
	} {
		plan := rewriteHybrid(tc.query)
		if plan.mediaBonus(tc.positive) == 0 || plan.mediaBonus(tc.negative) != 0 || plan.mediaBonus(MediaText{}) != 0 {
			t.Errorf("incorrect request for %q", tc.query)
		}
	}
}
