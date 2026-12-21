package mediaproc

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestIndexerVisualBacklogAndSentinel(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	dir := t.TempDir()
	goodFile := filepath.Join(dir, "good.jpg")
	badFile := filepath.Join(dir, "corrupt.jpg")
	missingFile := filepath.Join(dir, "missing.jpg")
	if err := os.WriteFile(goodFile, []byte("fake-good"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badFile, []byte("fake-bad"), 0o600); err != nil {
		t.Fatal(err)
	}

	_ = st.UpsertChat(ctx, store.Chat{ID: "c1", Kind: "individual", Name: "Ana"})
	_ = st.UpsertMessages(ctx, []store.Message{
		{ChatID: "c1", ID: "m1", TS: 1000, Kind: "media"},
		{ChatID: "c1", ID: "m2", TS: 2000, Kind: "media"},
		{ChatID: "c1", ID: "m3", TS: 3000, Kind: "media"},
	})
	_ = st.UpsertAttachment(ctx, store.Attachment{ChatID: "c1", MessageID: "m1", Ordinal: 0, Path: goodFile, Mime: "image/jpeg", Kind: "image"})
	_ = st.UpsertAttachment(ctx, store.Attachment{ChatID: "c1", MessageID: "m2", Ordinal: 0, Path: badFile, Mime: "image/jpeg", Kind: "image"})
	_ = st.UpsertAttachment(ctx, store.Attachment{ChatID: "c1", MessageID: "m3", Ordinal: 0, Path: missingFile, Mime: "image/jpeg", Kind: "image"})

	origInfo := visualInfoFn
	origBatch := extractVisualBatchFn
	t.Cleanup(func() {
		visualInfoFn = origInfo
		extractVisualBatchFn = origBatch
	})

	const model = "test-fp2"
	visualInfoFn = func(_ context.Context, _ string) (VisualInfo, error) {
		return VisualInfo{Version: "1.0.0", Backend: "test", Model: model, Dims: 8, Quant: "int8", PHash: "dhash64", Animals: true}, nil
	}
	extractVisualBatchFn = func(_ context.Context, _ string, paths []string) ([]VisualExtract, error) {
		var out []VisualExtract
		for _, p := range paths {
			if p == goodFile {
				out = append(out, VisualExtract{
					Path:    p,
					OK:      true,
					Model:   model,
					Dims:    8,
					DHash:   "0123456789abcdef",
					FullVec: []byte{127, 0, 0, 0, 0, 0, 0, 0},
				})
			} else {
				out = append(out, VisualExtract{Path: p, OK: false, Error: "corrupt"})
			}
		}
		return out, nil
	}

	idx := NewIndexer(st, IndexerConfig{DataDir: dir, VisualOn: true, Pace: time.Millisecond})
	// Run the visual loop directly for one backlog drain via processVisualBatch.
	page, err := st.PendingMediaForVisualIndex(ctx, model, 10, 0)
	if err != nil || len(page) != 3 {
		t.Fatalf("pending = %d, err=%v", len(page), err)
	}
	idx.ctx = ctx
	idx.processVisualBatch(model, page)

	counts, err := st.VisualIndexCounts(ctx, model)
	if err != nil {
		t.Fatal(err)
	}
	if counts.TotalImages != 3 || counts.Indexed != 1 || counts.Skipped != 2 || counts.Pending != 0 {
		t.Fatalf("unexpected visual counts after batch: %+v", counts)
	}
}
