package store

import (
	"context"
	"math"
	"testing"
)

func makeUnitInt8Vec(dims int, weights []float64) []byte {
	raw := make([]float64, dims)
	var maxAbs float64
	for i := 0; i < dims && i < len(weights); i++ {
		raw[i] = weights[i]
		if a := math.Abs(raw[i]); a > maxAbs {
			maxAbs = a
		}
	}
	out := make([]byte, dims)
	if maxAbs == 0 {
		return out
	}
	scale := 127.0 / maxAbs
	for i, v := range raw {
		q := int(math.Round(v * scale))
		if q > 127 {
			q = 127
		}
		if q < -127 {
			q = -127
		}
		out[i] = byte(int8(q))
	}
	return out
}

func TestVisualIndexLifecycleAndScoring(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.UpsertChat(ctx, Chat{ID: "c1", Kind: "individual", Name: "Marta"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, Chat{ID: "c2", Kind: "group", Name: "Transport"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertContact(ctx, "u1", "Marta"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetContactTag(ctx, "u1", "rescue"); err != nil {
		t.Fatal(err)
	}

	msgs := []Message{
		{ChatID: "c1", ID: "m_exact", SenderID: "u1", TS: 1000, Text: "Juniper handover", Kind: "media"},
		{ChatID: "c2", ID: "m_same_dog", SenderID: "u2", TS: 2000, Text: "same dog angle 2", Kind: "media"},
		{ChatID: "c2", ID: "m_bg_trap", SenderID: "u2", TS: 3000, Text: "same gravel different dog", Kind: "media"},
		{ChatID: "c2", ID: "m_receipt", SenderID: "u2", TS: 4000, Text: "white receipt", Kind: "media"},
		{ChatID: "c2", ID: "m_corrupt", SenderID: "u2", TS: 5000, Text: "broken", Kind: "media"},
		{ChatID: "c2", ID: "m_unsent", SenderID: "u2", TS: 6000, Text: "", Kind: "unsent"},
	}
	if err := st.UpsertMessages(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	for _, a := range []Attachment{
		{ChatID: "c1", MessageID: "m_exact", Ordinal: 0, Path: "/tmp/exact.jpg", Mime: "image/jpeg", Filename: "juniper.jpg", Kind: "image"},
		{ChatID: "c2", MessageID: "m_same_dog", Ordinal: 0, Path: "/tmp/dog2.jpg", Mime: "image/jpeg", Filename: "dog2.jpg", Kind: "image"},
		{ChatID: "c2", MessageID: "m_bg_trap", Ordinal: 0, Path: "/tmp/otherdog.jpg", Mime: "image/jpeg", Filename: "otherdog.jpg", Kind: "image"},
		{ChatID: "c2", MessageID: "m_receipt", Ordinal: 0, Path: "/tmp/receipt.jpg", Mime: "image/jpeg", Filename: "receipt.jpg", Kind: "image"},
		{ChatID: "c2", MessageID: "m_corrupt", Ordinal: 0, Path: "/tmp/corrupt.jpg", Mime: "image/jpeg", Filename: "corrupt.jpg", Kind: "image"},
		{ChatID: "c2", MessageID: "m_unsent", Ordinal: 0, Path: "/tmp/unsent.jpg", Mime: "image/jpeg", Filename: "unsent.jpg", Kind: "image"},
	} {
		if err := st.UpsertAttachment(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	const model = "apple-vision-fp2"
	pending, err := st.PendingMediaForVisualIndex(ctx, model, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Unsent message must be excluded from pending.
	if len(pending) != 5 {
		t.Fatalf("pending = %d, want 5", len(pending))
	}

	// Build 16-dim synthetic vectors with controlled cosine similarities:
	// query full = [1, 0, ...], query animal = [1, 0, ...]
	qFull := makeUnitInt8Vec(16, []float64{1, 0, 0, 0})
	qAnimal := makeUnitInt8Vec(16, []float64{1, 0, 0, 0})

	// exact thumbnail: dhash differs by 2 bits, full_cos ~ 0.75 (like 240x320 preview)
	vExactFull := makeUnitInt8Vec(16, []float64{0.75, 0.66, 0, 0})
	// same dog other angle: full_cos ~ 0.85, animal_cos ~ 0.93 -> combined = 0.40*0.85 + 0.60*0.93 = 0.898
	vDogFull := makeUnitInt8Vec(16, []float64{0.85, 0.527, 0, 0})
	vDogAnim := makeUnitInt8Vec(16, []float64{0.93, 0.368, 0, 0})
	// same gravel different dog: full_cos ~ 0.84, animal_cos ~ 0.68 -> combined = 0.40*0.84 + 0.60*0.68 = 0.744 (< 0.78 auto floor!)
	vTrapFull := makeUnitInt8Vec(16, []float64{0.84, 0.543, 0, 0})
	vTrapAnim := makeUnitInt8Vec(16, []float64{0.68, 0.733, 0, 0})
	// receipt false-positive collision: dhash differs by 4 bits, but full_cos ~ 0.30 (< 0.60 guard!)
	vReceiptFull := makeUnitInt8Vec(16, []float64{0.30, 0.954, 0, 0})

	err = st.SetVisualIndexBatch(ctx, []VisualFeature{
		{ChatID: "c1", MessageID: "m_exact", Ordinal: 0, Model: model, DHash: "ff00ff00ff00ff03", Dims: 16, FullVec: vExactFull, AnimalVec: vExactFull},
		{ChatID: "c2", MessageID: "m_same_dog", Ordinal: 0, Model: model, DHash: "00ff00ff00ff00ff", Dims: 16, FullVec: vDogFull, AnimalVec: vDogAnim},
		{ChatID: "c2", MessageID: "m_bg_trap", Ordinal: 0, Model: model, DHash: "0f0f0f0f0f0f0f0f", Dims: 16, FullVec: vTrapFull, AnimalVec: vTrapAnim},
		{ChatID: "c2", MessageID: "m_receipt", Ordinal: 0, Model: model, DHash: "ff00ff00ff00ff0f", Dims: 16, FullVec: vReceiptFull},
		{ChatID: "c2", MessageID: "m_corrupt", Ordinal: 0, Model: model, Dims: 0, FullVec: []byte{}},
		{ChatID: "c2", MessageID: "m_unsent", Ordinal: 0, Model: model, DHash: "ff00ff00ff00ff00", Dims: 16, FullVec: qFull},
	})
	if err != nil {
		t.Fatal(err)
	}

	stats, err := st.VisualIndexCounts(ctx, model)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalImages != 5 || stats.Indexed != 4 || stats.Skipped != 1 || stats.Pending != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// Auto mode: exact match ranks #1, same dog angle #2; background trap (<0.78) and receipt collision rejected!
	hits, err := st.SearchVisual(ctx, VisualQuery{
		Model:     model,
		Mode:      "auto",
		DHash:     "ff00ff00ff00ff00",
		DHashRot:  []string{"ff00ff00ff00ff00"},
		FullVec:   qFull,
		AnimalVec: qAnimal,
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("auto hits = %d (%+v), want 2", len(hits), hits)
	}
	if hits[0].Message.ID != "m_exact" || hits[0].MatchKind != "exact" {
		t.Fatalf("hit[0] = %+v, want m_exact exact", hits[0])
	}
	if hits[1].Message.ID != "m_same_dog" || hits[1].MatchKind != "similar" || !hits[1].HasAnimalSim {
		t.Fatalf("hit[1] = %+v, want m_same_dog similar with animal_sim", hits[1])
	}

	// Exact mode: only m_exact.
	exactHits, err := st.SearchVisual(ctx, VisualQuery{
		Model:     model,
		Mode:      "exact",
		DHash:     "1111111111111111",
		DHashRot:  []string{"1111111111111111", "ff00ff00ff00ff00"}, // matched via rotated dhash!
		FullVec:   qFull,
		AnimalVec: qAnimal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(exactHits) != 1 || exactHits[0].Message.ID != "m_exact" {
		t.Fatalf("exact rotated hits = %+v, want [m_exact]", exactHits)
	}

	// Similar mode (broader >= 0.72): ranks m_same_dog (0.898) > m_exact (0.750) > m_bg_trap (0.744).
	simHits, err := st.SearchVisual(ctx, VisualQuery{
		Model:     model,
		Mode:      "similar",
		DHash:     "aaaaaaaaaaaaaaaa",
		FullVec:   qFull,
		AnimalVec: qAnimal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(simHits) != 3 || simHits[0].Message.ID != "m_same_dog" || simHits[1].Message.ID != "m_exact" || simHits[2].Message.ID != "m_bg_trap" {
		t.Fatalf("similar hits = %+v, want [m_same_dog, m_exact, m_bg_trap]", simHits)
	}

	// ContactTag filter keeps only Marta's rescue chat (c1).
	tagHits, err := st.SearchVisual(ctx, VisualQuery{
		Model:      model,
		Mode:       "auto",
		DHash:      "ff00ff00ff00ff00",
		FullVec:    qFull,
		AnimalVec:  qAnimal,
		ContactTag: "rescue",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tagHits) != 1 || tagHits[0].Message.ID != "m_exact" {
		t.Fatalf("tag filtered hits = %+v, want [m_exact]", tagHits)
	}

	// UnsendMessage deletes media_visual_index and invalidates cache so unsent cannot steal limit=1 slot.
	if err := st.UnsendMessage(ctx, "c1", "m_exact", 9000); err != nil {
		t.Fatal(err)
	}
	afterUnsend, err := st.SearchVisual(ctx, VisualQuery{
		Model:     model,
		Mode:      "auto",
		DHash:     "ff00ff00ff00ff00",
		FullVec:   qFull,
		AnimalVec: qAnimal,
		Limit:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterUnsend) != 1 || afterUnsend[0].Message.ID != "m_same_dog" {
		t.Fatalf("after UnsendMessage expected m_same_dog to fill limit=1, got %+v", afterUnsend)
	}

	// UpsertAttachment on a previously skipped (dims=0) attachment clears the sentinel so it becomes pending again.
	if err := st.UpsertAttachment(ctx, Attachment{
		ChatID: "c2", MessageID: "m_corrupt", Ordinal: 0,
		Path: "/tmp/corrupt_fixed.jpg", Mime: "image/jpeg", Filename: "corrupt_fixed.jpg", Size: 1234, Kind: "image",
	}); err != nil {
		t.Fatal(err)
	}
	pendingAfterFix, err := st.PendingMediaForVisualIndex(ctx, model, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pendingAfterFix) != 1 || pendingAfterFix[0].MessageID != "m_corrupt" {
		t.Fatalf("expected m_corrupt to re-enter pending queue after UpsertAttachment, got %+v", pendingAfterFix)
	}

	// mergeChat migrates media_visual_index rows to the surviving chat without losing them.
	if err := st.UpsertChat(ctx, Chat{ID: "c3_target", Kind: "group", Name: "Merged Transport"}); err != nil {
		t.Fatal(err)
	}
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := mergeChat(ctx, tx, "c2", "c3_target", false); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	st.dropVisualCache()
	mergedHits, err := st.SearchVisual(ctx, VisualQuery{
		Model:     model,
		Mode:      "auto",
		DHash:     "00ff00ff00ff00ff",
		FullVec:   qFull,
		AnimalVec: qAnimal,
		ChatIDs:   []string{"c3_target"},
		Limit:     5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mergedHits) != 1 || mergedHits[0].Message.ChatID != "c3_target" || mergedHits[0].Message.ID != "m_same_dog" {
		t.Fatalf("expected merged visual hit under c3_target, got %+v", mergedHits)
	}
}

func TestVisualIndexAcrossStoreProcesses(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/test.db"
	writer, err := Open(path)
	must(t, err)
	defer writer.Close()
	reader, err := Open(path)
	must(t, err)
	defer reader.Close()
	a := Attachment{ChatID: "one", MessageID: "item", Mime: "image/jpeg", Path: "first.jpg", Kind: "image"}
	must(t, writer.UpsertChat(ctx, Chat{ID: "one", Kind: "individual"}))
	must(t, writer.UpsertMessages(ctx, []Message{{ChatID: "one", ID: "item", Kind: "media", TS: 100}}))
	must(t, writer.UpsertAttachment(ctx, a))
	q := VisualQuery{Model: "demo", Mode: "similar", FullVec: []byte{127, 0}, WithoutFiles: true}
	must(t, writer.SetVisualIndex(ctx, VisualFeature{ChatID: "one", MessageID: "item", Model: q.Model, Dims: 2, FullVec: q.FullVec, SourceHash: SingleAttachmentSourceHash(a)}))
	hits, err := reader.SearchVisual(ctx, q)
	must(t, err)
	if len(hits) != 1 {
		t.Fatalf("expected initial visual match, got %d", len(hits))
	}
	a.Path = "replacement.jpg"
	must(t, writer.UpsertAttachment(ctx, a))
	hits, err = reader.SearchVisual(ctx, q)
	must(t, err)
	if len(hits) != 0 {
		t.Error("other process still matches the removed file")
	}
	must(t, writer.SetVisualIndex(ctx, VisualFeature{ChatID: "one", MessageID: "item", Model: q.Model, Dims: 2, FullVec: q.FullVec, SourceHash: SingleAttachmentSourceHash(a)}))
	hits, err = reader.SearchVisual(ctx, q)
	must(t, err)
	if len(hits) != 1 {
		t.Error("replacement never appeared in existing reader")
	}
}
