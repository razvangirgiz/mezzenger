package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/embed"
)

func TestSemanticSearchRanksByMeaning(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "adopt", SenderID: "ana", TS: 10, Text: "I want to adopt the puppy this week", Kind: "text"},
		{ChatID: "b", ID: "invoice", SenderID: "ion", TS: 20, Text: "the invoice for the transport is attached", Kind: "text"},
		{ChatID: "a", ID: "again", SenderID: "ana", TS: 30, Text: "can I adopt that puppy", Kind: "text"},
	}))
	got, err := s.SemanticSearch(ctx, embed.Hash(), SemanticQuery{
		Text:     "adopt the puppy",
		Limit:    5,
		MinScore: 0.2,
	})
	must(t, err)
	if got.Model != "local-hash-v1:64" || got.Indexed != 3 || got.Pending != 0 {
		t.Fatalf("index: %+v", got)
	}
	if len(got.Matches) == 0 || got.Matches[0].ID == "invoice" {
		t.Fatalf("top hit: %+v", got.Matches)
	}
	for _, m := range got.Matches {
		if m.ID == "invoice" {
			t.Fatalf("invoice passed the score floor: %+v", got.Matches)
		}
	}
	if got.Matches[0].Score < got.Matches[len(got.Matches)-1].Score {
		t.Fatalf("scores not sorted: %+v", got.Matches)
	}

	again, err := s.SemanticSearch(ctx, embed.Hash(), SemanticQuery{Text: "adopt the puppy", Limit: 5, MinScore: 0.2})
	must(t, err)
	if again.Indexed != 0 || again.Pending != 0 {
		t.Fatalf("second call reindexed: %+v", again)
	}

	filtered, err := s.SemanticSearch(ctx, embed.Hash(), SemanticQuery{
		Text: "adopt the puppy", ChatID: "b", Limit: 5, MinScore: 0.2,
	})
	must(t, err)
	if len(filtered.Matches) != 0 {
		t.Fatalf("chat filter: %+v", filtered.Matches)
	}
}

func TestSemanticSearchKeepsIdenticalMessageIDsInTheirOwnChats(t *testing.T) {
	s, ctx := open(t), context.Background()
	const phrase = "adopt the puppy"
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "shared", SenderID: "ana", TS: 10, Text: phrase, Kind: "text"},
		{ChatID: "b", ID: "shared", SenderID: "ion", TS: 20, Text: phrase, Kind: "text"},
	}))
	for _, tc := range []struct {
		name string
		q    SemanticQuery
		want []string
	}{
		{"global", SemanticQuery{}, []string{"b", "a"}},
		{"chat", SemanticQuery{ChatID: "b"}, []string{"b"}},
		{"sender", SemanticQuery{SenderID: "ana"}, []string{"a"}},
		{"time", SemanticQuery{Since: 20}, []string{"b"}},
		{"both chats", SemanticQuery{Until: 21}, []string{"b", "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.q.Text, tc.q.MinScore, tc.q.Limit = phrase, 0.99, 10
			got, err := s.SemanticSearch(ctx, embed.Hash(), tc.q)
			must(t, err)
			if len(got.Matches) != len(tc.want) {
				t.Fatalf("want chats %v, got %+v", tc.want, got.Matches)
			}
			for i, chat := range tc.want {
				if m := got.Matches[i]; m.ChatID != chat || m.ID != "shared" {
					t.Fatalf("match %d: want %s/shared, got %s/%s", i, chat, m.ChatID, m.ID)
				}
			}
		})
	}
}

// remoteHash stands for an external embedder: it is not local, so the archive
// is indexed a batch per call.
type remoteHash struct{ embed.Embedder }

func TestSemanticSearchIndexesIncrementally(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "old", SenderID: "a", TS: 1, Text: "uniqueold alpha bravo", Kind: "text"},
		{ChatID: "c", ID: "mid", SenderID: "a", TS: 2, Text: "uniquemid alpha bravo", Kind: "text"},
		{ChatID: "c", ID: "new", SenderID: "a", TS: 3, Text: "uniquenew alpha bravo", Kind: "text"},
	}))
	first, err := s.SemanticSearch(ctx, remoteHash{embed.Hash()}, SemanticQuery{
		Text: "uniquenew", Limit: 5, MinScore: 0.2, IndexBatch: 1,
	})
	must(t, err)
	if first.Indexed != 1 || first.Pending != 2 {
		t.Fatalf("first batch: indexed=%d pending=%d", first.Indexed, first.Pending)
	}
	if len(first.Matches) != 1 || first.Matches[0].ID != "new" {
		t.Fatalf("only the indexed message should match: %+v", first.Matches)
	}
	rest, err := s.SemanticSearch(ctx, remoteHash{embed.Hash()}, SemanticQuery{
		Text: "uniqueold", Limit: 5, MinScore: 0.2, IndexBatch: 10,
	})
	must(t, err)
	if rest.Pending != 0 {
		t.Fatalf("pending after catch-up: %d", rest.Pending)
	}
	if len(rest.Matches) != 1 || rest.Matches[0].ID != "old" {
		t.Fatalf("old message: %+v", rest.Matches)
	}
}

func TestEditDropsStaleEmbedding(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "m", SenderID: "a", TS: 10, Text: "I want to adopt the puppy", Kind: "text"},
	}))
	_, err := s.SemanticSearch(ctx, embed.Hash(), SemanticQuery{Text: "adopt the puppy", Limit: 5, MinScore: 0.2})
	must(t, err)
	must(t, s.EditMessage(ctx, "c", "m", "the invoice is attached", 11))
	got, err := s.SemanticSearch(ctx, embed.Hash(), SemanticQuery{Text: "adopt the puppy", Limit: 5, MinScore: 0.2})
	must(t, err)
	if len(got.Matches) != 0 {
		t.Fatalf("stale vector survived the edit: %+v", got.Matches)
	}
	got, err = s.SemanticSearch(ctx, embed.Hash(), SemanticQuery{Text: "invoice attached", Limit: 5, MinScore: 0.2})
	must(t, err)
	if len(got.Matches) != 1 || got.Matches[0].Text != "the invoice is attached" {
		t.Fatalf("edited text not reindexed: %+v", got.Matches)
	}
}

func TestEmbeddingComputedBeforeEditIsNotStored(t *testing.T) {
	s, ctx := open(t), context.Background()
	msg := Message{ChatID: "c", ID: "m", TS: 10, Text: "old words", Kind: "text"}
	must(t, s.UpsertMessages(ctx, []Message{msg}))
	model := embed.Hash()
	vectors, err := model.Embed(ctx, []string{msg.Text})
	must(t, err)
	must(t, s.EditMessage(ctx, msg.ChatID, msg.ID, "new words", 20))
	must(t, s.storeVectors(ctx, model.Name(), []vectorRow{{chatID: msg.ChatID, id: msg.ID, text: msg.Text, vector: vectors[0]}}))
	result, err := s.SemanticSearch(ctx, model, SemanticQuery{Text: "new words", MinScore: 0.99})
	must(t, err)
	if result.Indexed != 1 || len(result.Matches) != 1 || result.Matches[0].Text != "new words" {
		t.Fatalf("a stale embedding prevented reindexing the edited text: %+v", result)
	}
}

func TestEmbeddingsMigrationIsIdempotent(t *testing.T) {
	path := t.TempDir() + "/emb.db"
	s := openAt(t, path)
	if _, err := s.db.Exec(`DROP TABLE IF EXISTS message_embeddings; PRAGMA user_version = 5`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())
	reopened := openAt(t, path)
	var name string
	err := reopened.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'message_embeddings'`).Scan(&name)
	must(t, err)
	if name != "message_embeddings" {
		t.Fatalf("table: %q", name)
	}
	if err = addEmbeddings(reopened.db.w); err != nil {
		t.Fatal(err)
	}
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version: %d", version)
	}
}

// The offline embedder indexes the whole backlog on the first search, so an
// old message is found right away instead of after dozens of searches.
func TestLocalEmbedderIndexesTheWholeBacklogAtOnce(t *testing.T) {
	s, ctx := open(t), context.Background()
	var msgs []Message
	for i := 0; i < 2500; i++ {
		msgs = append(msgs, Message{ChatID: "c", ID: fmt.Sprintf("m%04d", i), SenderID: "a", TS: int64(i + 1), Text: fmt.Sprintf("mesaj obisnuit %d", i), Kind: "text"})
	}
	msgs[0].Text = "cainele ajunge sambata la Londra"
	must(t, s.UpsertMessages(ctx, msgs))
	got, err := s.SemanticSearch(ctx, embed.Hash(), SemanticQuery{Text: "cand ajunge cainele la Londra", Limit: 3, MinScore: 0.2, IndexBatch: 256})
	must(t, err)
	if got.Pending != 0 || got.Indexed != 2500 || len(got.Matches) == 0 || got.Matches[0].ID != "m0000" {
		t.Fatalf("indexed=%d pending=%d matches=%+v", got.Indexed, got.Pending, got.Matches)
	}
}

// The vector cache follows filters, edits and new messages.
func TestSemanticCacheFollowsChanges(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "a", SenderID: "x", TS: 1, Text: "adopt the puppy", Kind: "text"},
		{ChatID: "d", ID: "b", SenderID: "y", TS: 2, Text: "adopt the puppy today", Kind: "text"},
	}))
	q := SemanticQuery{Text: "adopt puppy", Limit: 5, MinScore: 0.2}
	got, err := s.SemanticSearch(ctx, embed.Hash(), q)
	must(t, err)
	if len(got.Matches) != 2 || got.Matches[0].ID != "b" && got.Matches[0].Score == got.Matches[1].Score {
		t.Fatalf("both: %+v", got.Matches)
	}
	for _, f := range []SemanticQuery{{ChatID: "c"}, {SenderID: "x"}, {Until: 2}, {Since: 2}} {
		f.Text, f.Limit, f.MinScore = q.Text, 5, 0.2
		got, err = s.SemanticSearch(ctx, embed.Hash(), f)
		must(t, err)
		if len(got.Matches) != 1 {
			t.Fatalf("filter %+v: %+v", f, got.Matches)
		}
	}
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "n", SenderID: "x", TS: 3, Text: "puppy adopt", Kind: "text"}}))
	got, err = s.SemanticSearch(ctx, embed.Hash(), q)
	must(t, err)
	if len(got.Matches) != 3 {
		t.Fatalf("new message missing: %+v", got.Matches)
	}
}

// Another process moving a message to another chat (a merge) leaves the
// vector count unchanged. Filtered searches read the filter from the archive.
func TestSemanticCacheRecoversFromAMoveByAnotherProcess(t *testing.T) {
	path := t.TempDir() + "/moved.db"
	s, other := openAt(t, path), openAt(t, path)
	ctx := context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "old", ID: "m", SenderID: "x", TS: 1, Text: "adopt the puppy", Kind: "text"}}))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "unrelated", ID: "m", SenderID: "x", TS: 2, Text: "adopt the puppy", Kind: "text"}}))
	q := SemanticQuery{Text: "adopt puppy", Limit: 5, MinScore: 0.2}
	got, err := s.SemanticSearch(ctx, embed.Hash(), q)
	must(t, err)
	if len(got.Matches) != 2 {
		t.Fatalf("indexed: %+v", got.Matches)
	}
	_, err = other.db.w.Exec(`UPDATE messages SET chat_id = 'new' WHERE chat_id = 'old'`)
	must(t, err)
	_, err = other.db.w.Exec(`UPDATE message_embeddings SET chat_id = 'new' WHERE chat_id = 'old'`)
	must(t, err)
	// A filtered search right away, with no search in between to refresh
	// the cache, already finds the message in its new chat.
	q.ChatID = "new"
	got, err = s.SemanticSearch(ctx, embed.Hash(), q)
	must(t, err)
	if len(got.Matches) != 1 || got.Matches[0].ChatID != "new" {
		t.Fatalf("after move: %+v", got.Matches)
	}
}

func TestSemanticSearchBackfillsPastStaleTopCandidates(t *testing.T) {
	path := t.TempDir() + "/backfill.db"
	s, other := openAt(t, path), openAt(t, path)
	ctx := context.Background()
	const phrase = "adopt the puppy"
	var msgs []Message
	for i := range 16 {
		chatID, text := "old", phrase
		if i < 4 {
			chatID, text = "stays", phrase+" this week"
		}
		msgs = append(msgs, Message{ChatID: chatID, ID: fmt.Sprint(i), TS: int64(i), Text: text, Kind: "text"})
	}
	must(t, s.UpsertMessages(ctx, msgs))
	q := SemanticQuery{Text: phrase, Limit: 2, MinScore: 0.05}
	emb := embed.Hash()
	first, err := s.SemanticSearch(ctx, emb, q)
	must(t, err)
	if len(first.Matches) != 2 || first.Matches[0].ChatID != "old" {
		t.Fatalf("expected the moved messages to rank first: %+v", first.Matches)
	}
	_, err = other.db.w.Exec(`
		UPDATE messages SET chat_id = 'new' WHERE chat_id = 'old';
		UPDATE message_embeddings SET chat_id = 'new' WHERE chat_id = 'old';
	`)
	must(t, err)
	got, err := s.SemanticSearch(ctx, emb, q)
	must(t, err)
	if len(got.Matches) != 2 || got.Matches[0].ChatID != "stays" || got.Matches[0].ID != "3" ||
		got.Matches[1].ChatID != "stays" || got.Matches[1].ID != "2" {
		t.Fatalf("expected the next two valid matches in order: %+v", got.Matches)
	}
}

func TestRankVectorHitsKeepsScoreAndAllTieBreakers(t *testing.T) {
	var vecs vectorSet
	for _, tc := range []struct {
		chat, id string
		ts       int64
		score    float32
	}{
		{"a", "below", 1, 0.25},
		{"b", "a", 1, 0.5},
		{"a", "c", 1, 0.5},
		{"a", "b", 1, 0.5},
		{"a", "a", 1, 0.5},
		{"z", "a", 2, 0.5},
		{"z", "best", 0, 1},
	} {
		vecs.entries = append(vecs.entries, vecEntry{
			vectorLocation: vectorLocation{key: MessageKey{ChatID: tc.chat, MessageID: tc.id}, ts: tc.ts},
			vec:            []float32{tc.score},
		})
	}
	got, more := rankVectorHits(&vecs, nil, []float32{1}, 0.5, 4, nil)
	if len(got) != 4 || !more {
		t.Fatalf("expected four of six candidates, got %d, more=%t", len(got), more)
	}
	want := []MessageKey{{ChatID: "z", MessageID: "best"}, {ChatID: "z", MessageID: "a"}, {ChatID: "a", MessageID: "a"}, {ChatID: "a", MessageID: "b"}}
	for i, key := range want {
		if got[i].key != key {
			t.Fatalf("rank %d: got %+v, want %+v", i, got[i].key, key)
		}
	}
	if got[0].score != 1 || got[1].ts != 2 {
		t.Fatalf("higher score must outrank newer time: %+v", got)
	}
	rest, _ := rankVectorHits(&vecs, nil, []float32{1}, 0.5, 0, &got[3])
	if len(rest) != 2 || rest[0].key != (MessageKey{ChatID: "a", MessageID: "c"}) ||
		rest[1].key != (MessageKey{ChatID: "b", MessageID: "a"}) {
		t.Fatalf("unexpected ranked remainder: %+v", rest)
	}
}
