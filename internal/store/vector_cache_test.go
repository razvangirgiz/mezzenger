package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"sync"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/embed"
)

func vectorKeys(v *vectorSet) map[MessageKey]string {
	out := map[MessageKey]string{}
	for _, e := range v.entries {
		out[e.key] = e.textHash
	}
	return out
}

func indexAll(t *testing.T, s *Store) {
	t.Helper()
	_, caughtUp, err := s.IndexEmbeddingsBatch(context.Background(), embed.Hash(), maxIndexBatch)
	must(t, err)
	if !caughtUp {
		t.Fatal("not caught up")
	}
}

// checkVectorIndex compares the cached set with one decoded from scratch.
func checkVectorIndex(t *testing.T, s *Store, path string) *vectorSet {
	t.Helper()
	model := embed.Hash().Name()
	got, err := s.vectorIndex(context.Background(), model)
	must(t, err)
	want, err := openAt(t, path).vectorIndex(context.Background(), model)
	must(t, err)
	if len(got.entries) != len(want.entries) || !reflect.DeepEqual(vectorKeys(got), vectorKeys(want)) {
		t.Fatalf("cached vectors %v, stored %v", vectorKeys(got), vectorKeys(want))
	}
	return got
}

func TestVectorIndexAddsNewVectorsWithoutRebuilding(t *testing.T) {
	path := t.TempDir() + "/grow.db"
	s, other := openAt(t, path), openAt(t, path)
	ctx := context.Background()
	add := func(w *Store, id string) {
		must(t, w.UpsertMessages(ctx, []Message{{ChatID: "c", ID: id, SenderID: "x", TS: 1, Text: "text of " + id, Kind: "text"}}))
		indexAll(t, w)
	}
	add(s, "a")
	add(s, "b")
	first := checkVectorIndex(t, s, path)
	add(s, "c")
	second := checkVectorIndex(t, s, path)
	add(other, "d")
	third := checkVectorIndex(t, s, path)
	for i, v := range []*vectorSet{second, third} {
		if &v.entries[0].vec[0] != &first.entries[0].vec[0] {
			t.Errorf("growth %d decoded the old vectors again", i+1)
		}
	}
	if len(first.entries) != 2 || len(second.entries) != 3 {
		t.Fatalf("a set in use by another search changed: %d, %d", len(first.entries), len(second.entries))
	}
}

// SQLite gives the rowid of a deleted newest vector to the next one. Text read
// from a photo replaces that photo's vector this way.
func TestVectorIndexNoticesAReusedRowid(t *testing.T) {
	path := t.TempDir() + "/reuse.db"
	s, other := openAt(t, path), openAt(t, path)
	ctx := context.Background()
	msg := func(id string) Message {
		return Message{ChatID: "c", ID: id, SenderID: "x", TS: 1, Text: "text of " + id, Kind: "media"}
	}
	must(t, s.UpsertMessages(ctx, []Message{msg("a"), msg("b")}))
	indexAll(t, s)
	before := checkVectorIndex(t, s, path)

	newest := before.entries[len(before.entries)-1].key
	changed, err := other.SetMediaText(ctx, newest.ChatID, newest.MessageID, MediaTextOCR, "text in the photo", "")
	must(t, err)
	if !changed {
		t.Fatal("photo text not stored")
	}
	indexAll(t, other)
	after := checkVectorIndex(t, s, path)
	if after.mark.count != before.mark.count || after.mark.maxRow != before.mark.maxRow {
		t.Fatalf("the rowid was not reused, so this test proves nothing: %+v %+v", before.mark, after.mark)
	}

	// The same replacement followed by a new message looks like plain growth.
	_, err = other.SetMediaText(ctx, newest.ChatID, newest.MessageID, MediaTextOCR, "corrected photo text", "")
	must(t, err)
	indexAll(t, other)
	must(t, other.UpsertMessages(ctx, []Message{msg("later")}))
	indexAll(t, other)
	checkVectorIndex(t, s, path)

	// So does a deletion hidden by two additions.
	_, err = other.db.w.Exec(`DELETE FROM message_embeddings WHERE message_id = 'a'`)
	must(t, err)
	_, err = other.db.w.Exec(`DELETE FROM messages WHERE id = 'a'`)
	must(t, err)
	must(t, other.UpsertMessages(ctx, []Message{msg("x"), msg("y")}))
	indexAll(t, other)
	checkVectorIndex(t, s, path)
}

func TestVectorIndexWhileMessagesArrive(t *testing.T) {
	path := t.TempDir() + "/race.db"
	s := openAt(t, path)
	ctx := context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "first", SenderID: "x", TS: 1, Text: "adopt the puppy", Kind: "text"}}))
	indexAll(t, s)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 30 {
				if _, err := s.HybridSearch(ctx, embed.Hash(), HybridQuery{Text: "adopt puppy", Limit: 5}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for i := range 30 {
		must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: fmt.Sprint(i), SenderID: "x", TS: int64(i), Text: fmt.Sprintf("puppy %d", i), Kind: "text"}}))
		if _, _, err := s.IndexEmbeddingsBatch(ctx, embed.Hash(), 10); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	indexAll(t, s)
	if v := checkVectorIndex(t, s, path); len(v.entries) != 31 {
		t.Fatalf("got %d vectors", len(v.entries))
	}
}

func TestRankVectorHitsIsTheSameOnSeveralGoroutines(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var vecs vectorSet
	allowed := map[int64]vectorLocation{}
	for i := range 501 {
		loc := vectorLocation{key: MessageKey{ChatID: fmt.Sprint(i % 7), MessageID: fmt.Sprint(i)}, ts: int64(i % 5)}
		// Few distinct scores, so that ties are common.
		vecs.entries = append(vecs.entries, vecEntry{vectorLocation: loc, rowID: int64(i), vec: []float32{float32(rng.IntN(9)-2) / 8}})
		if i%3 == 0 {
			allowed[int64(i)] = loc
		}
	}
	mark := vecHit{vectorLocation: vecs.entries[10].vectorLocation, score: 0.5}
	for _, n := range []int{0, 1, 8, 200, 1000} {
		for _, filter := range []map[int64]vectorLocation{nil, allowed, {}} {
			for _, below := range []*vecHit{nil, &mark} {
				want, wantMore := rankVectorHitsWith(1, &vecs, filter, []float32{1}, 0.2, n, below)
				for _, workers := range []int{2, 3, 4} {
					got, more := rankVectorHitsWith(workers, &vecs, filter, []float32{1}, 0.2, n, below)
					if more != wantMore || len(got) != len(want) {
						t.Fatalf("n=%d workers=%d: %d hits more=%t, want %d more=%t", n, workers, len(got), more, len(want), wantMore)
					}
					for i := range got {
						if got[i] != want[i] {
							t.Fatalf("n=%d workers=%d rank %d: %+v, want %+v", n, workers, i, got[i], want[i])
						}
					}
				}
			}
		}
	}
	if hits, more := rankVectorHitsWith(4, &vectorSet{}, nil, []float32{1}, 0, 5, nil); len(hits) != 0 || more {
		t.Fatal("hits from an empty set")
	}
}

func TestEmbeddingCountsFollowTheArchive(t *testing.T) {
	path := t.TempDir() + "/counts.db"
	s, other := openAt(t, path), openAt(t, path)
	ctx := context.Background()
	emb := embed.Hash()
	check := func(step string, indexed, pending int) {
		t.Helper()
		for range 2 { // The second answer comes from memory.
			i, p, err := s.EmbeddingCounts(ctx, emb.Name())
			must(t, err)
			if i != indexed || p != pending {
				t.Fatalf("%s: indexed=%d pending=%d, want %d and %d", step, i, p, indexed, pending)
			}
		}
	}
	msg := func(id, text string) []Message {
		return []Message{{ChatID: "c", ID: id, SenderID: "x", TS: 1, Text: text, Kind: "text"}}
	}
	check("empty", 0, 0)
	must(t, s.UpsertMessages(ctx, append(msg("a", "one"), msg("b", "two")...)))
	check("two messages", 0, 2)
	must(t, other.UpsertMessages(ctx, msg("c", "three")))
	check("a message from another process", 0, 3)
	_, _, err := other.IndexEmbeddingsBatch(ctx, emb, 2)
	must(t, err)
	check("partly indexed by another process", 2, 1)
	indexAll(t, s)
	check("indexed", 3, 0)
	must(t, s.UpsertMessages(ctx, msg("a", "one, edited")))
	check("edited", 2, 1)
}
