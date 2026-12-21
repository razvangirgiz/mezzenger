package store

import (
	"context"
	"testing"
)

func mediaLifecycleFixture(t *testing.T) (*Store, Attachment) {
	t.Helper()
	ctx := context.Background()
	s, err := Open(":memory:")
	must(t, err)
	t.Cleanup(func() { s.Close() })
	must(t, s.UpsertChat(ctx, Chat{ID: "origin", Kind: "individual"}))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "origin", ID: "item", Kind: "media", TS: 100}}))
	a := Attachment{ChatID: "origin", MessageID: "item", Path: "first.jpg", Mime: "image/jpeg", Kind: "image", Width: 20, Height: 20}
	must(t, s.UpsertAttachment(ctx, a))
	changed, err := s.SetMediaText(ctx, "origin", "item", MediaTextOCR, "first scan", AttachmentSourceHash([]Attachment{a}))
	must(t, err)
	if !changed {
		t.Fatal("missing initial scan")
	}
	return s, a
}

func TestMediaReplacedDuringIndex(t *testing.T) {
	ctx := context.Background()
	s, first := mediaLifecycleFixture(t)
	current := first
	current.Path = "second.jpg"
	v := VisualFeature{ChatID: "origin", MessageID: "item", Model: "demo", Dims: 2, FullVec: []byte{1, 2}, SourceHash: SingleAttachmentSourceHash(first)}
	must(t, s.SetVisualIndex(ctx, v))
	must(t, s.UpsertAttachment(ctx, current))
	pending, err := s.PendingMediaForOCR(ctx, 5, 0)
	must(t, err)
	if len(pending) != 1 {
		t.Errorf("replacement not pending OCR: %d", len(pending))
	}
	_, err = s.SetMediaText(ctx, "origin", "item", MediaTextOCR, "second scan", AttachmentSourceHash([]Attachment{current}))
	must(t, err)
	currentVec := v
	currentVec.SourceHash = SingleAttachmentSourceHash(current)
	must(t, s.SetVisualIndex(ctx, currentVec))
	// Slow workers finish the earlier download after its replacement was indexed.
	must(t, s.SetVisualIndex(ctx, v))
	_, err = s.SetMediaText(ctx, "origin", "item", MediaTextOCR, "late scan", AttachmentSourceHash([]Attachment{first}))
	must(t, err)
	_, err = s.IndexedImage(ctx, MessageKey{ChatID: "origin", MessageID: "item"}, nil)
	if err != nil {
		t.Errorf("late result overwrote current visual index: %v", err)
	}
	must(t, s.UpsertAttachment(ctx, current))
	mt, err := s.MediaTextForMessage(ctx, "origin", "item")
	must(t, err)
	if mt.OCR != "second scan" {
		t.Errorf("stale OCR or identical redownload discarded the scan: %q", mt.OCR)
	}
	must(t, s.storeVectors(ctx, "demo", []vectorRow{{chatID: "origin", id: "item", text: "first scan", media: MediaText{OCR: "first scan"}, vector: []float32{1, 0}}}))
	indexed, pendingVec, err := s.EmbeddingCounts(ctx, "demo")
	must(t, err)
	if indexed != 0 || pendingVec != 1 {
		t.Errorf("delayed vector suppressed reindex: indexed=%d pending=%d", indexed, pendingVec)
	}
}

func TestMediaUnsendClearsAllDerivedData(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		ctx := context.Background()
		s, _ := mediaLifecycleFixture(t)
		_, err := s.db.ExecContext(ctx, "INSERT INTO message_embeddings(chat_id,message_id,model,dims,vector,text_hash) VALUES ('origin','item','demo',1,x'00000000','test')")
		must(t, err)
		if snapshot {
			must(t, s.UpsertMessages(ctx, []Message{{ChatID: "origin", ID: "item", Kind: "unsent", TS: 100}}))
		} else {
			must(t, s.UnsendMessage(ctx, "origin", "item", 200))
		}
		mt, err := s.MediaTextForMessage(ctx, "origin", "item")
		must(t, err)
		if !mt.Empty() {
			t.Errorf("snapshot %v: OCR retained after unsend", snapshot)
		}
		indexed, _, err := s.EmbeddingCounts(ctx, "demo")
		must(t, err)
		if indexed != 0 {
			t.Errorf("snapshot %v: embedding retained after unsend", snapshot)
		}
	}
}

func TestMediaTextFollowsMergedMessage(t *testing.T) {
	ctx := context.Background()
	s, _ := mediaLifecycleFixture(t)
	must(t, s.UpsertChat(ctx, Chat{ID: "dest", Kind: "individual"}))
	tx, err := s.db.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	must(t, mergeChat(ctx, tx, "origin", "dest", false))
	must(t, tx.Commit())
	mt, err := s.MediaTextForMessage(ctx, "dest", "item")
	must(t, err)
	if mt.OCR != "first scan" {
		t.Error("merged message lost OCR")
	}
	var old int
	must(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM message_media_text WHERE chat_id='origin'`).Scan(&old))
	if old != 0 {
		t.Error("orphaned extraction in deleted chat")
	}
}
