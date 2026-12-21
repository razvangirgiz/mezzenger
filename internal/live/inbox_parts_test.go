package live

import (
	"context"
	"strings"
	"sync"
	"testing"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// The files of one inbox message can arrive in separate Lightspeed tables.
// A file that arrives while the first download runs, or after it finished,
// is downloaded too; the first attempt's success does not clear it, and a
// replay of the whole album fetches nothing again.
func TestInboxFilesInSeparateTables(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	hits := map[string]int{}
	syncer, st := inboxSyncer(t, fetchFunc(func(ctx context.Context, rawURL string, _ int64) ([]byte, error) {
		mu.Lock()
		hits[rawURL]++
		first := rawURL == "https://cdn.example/a.jpg" && hits[rawURL] == 1
		mu.Unlock()
		if first {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []byte("jpeg:" + rawURL), nil
	}))
	ctx := context.Background()
	blob := func(index int64, name string) *table.LSInsertBlobAttachment {
		return &table.LSInsertBlobAttachment{
			ThreadKey: 555, MessageId: "mid.album", AttachmentFbid: "fbid-" + name, AttachmentIndex: index,
			AttachmentType: table.AttachmentTypeImage, PlayableUrl: "https://cdn.example/" + name + ".jpg",
			PlayableUrlMimeType: "image/jpeg", TimestampMs: 2000,
		}
	}
	apply := func(tbl *table.LSTable) {
		t.Helper()
		tbl.LSVerifyThreadExists = []*table.LSVerifyThreadExists{{ThreadKey: 555, ThreadType: table.ONE_TO_ONE}}
		if err := syncer.ApplyTable(ctx, tbl); err != nil {
			t.Fatal(err)
		}
	}

	// Table 1: the message and its first image. Its download blocks.
	apply(&table.LSTable{
		LSInsertMessage:        []*table.LSInsertMessage{{ThreadKey: 555, MessageId: "mid.album", SenderId: 555, TimestampMs: 2000}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{blob(0, "a")},
	})
	<-started
	// Table 2, while the first download runs: the second image alone.
	apply(&table.LSTable{LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{blob(1, "b")}})
	d, err := st.Download(ctx, "fb:live:555", "mid.album")
	if err != nil || d.Version != 2 || !strings.Contains(string(d.Payload), "a.jpg") || !strings.Contains(string(d.Payload), "b.jpg") {
		t.Fatalf("second table not merged: %+v %v", d, err)
	}
	close(release)
	waitFiles(t, st, "fb:live:555", "mid.album", 2)
	d = waitDownload(t, st, "fb:live:555", "mid.album", func(d store.MediaDownload) bool { return d.State == store.DownloadDone })
	waitIdle(t, syncer)
	if len(d.Payload) != 0 || d.Version != 2 {
		t.Fatalf("after both: %+v", d)
	}

	// Table 3, after the download finished: a third image reopens it.
	apply(&table.LSTable{LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{blob(2, "c")}})
	files := waitFiles(t, st, "fb:live:555", "mid.album", 3)
	waitDownload(t, st, "fb:live:555", "mid.album", func(d store.MediaDownload) bool { return d.State == store.DownloadDone && d.Version == 3 })
	waitIdle(t, syncer)
	for i, f := range files {
		if f.Ordinal != i {
			t.Fatalf("ordinals: %+v", files)
		}
	}

	// A replay of the whole album fetches nothing and leaves the row done.
	apply(&table.LSTable{
		LSInsertMessage:        []*table.LSInsertMessage{{ThreadKey: 555, MessageId: "mid.album", SenderId: 555, TimestampMs: 2000}},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{blob(0, "a"), blob(1, "b"), blob(2, "c")},
	})
	waitIdle(t, syncer)
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"a", "b", "c"} {
		if n := hits["https://cdn.example/"+name+".jpg"]; n != 1 {
			t.Fatalf("%s fetched %d times: %v", name, n, hits)
		}
	}
	if d, _ = st.Download(ctx, "fb:live:555", "mid.album"); d.State != store.DownloadDone || len(d.Payload) != 0 || d.Version != 3 {
		t.Fatalf("replay touched the done row: %+v", d)
	}
}

// A retry of a partly saved album fetches only the files still missing.
func TestInboxRetryFetchesOnlyMissingFiles(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	syncer, st := inboxSyncer(t, fetchFunc(func(_ context.Context, rawURL string, _ int64) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		hits[rawURL]++
		if strings.HasSuffix(rawURL, "b.jpg") && hits[rawURL] == 1 {
			return nil, context.DeadlineExceeded
		}
		return []byte("jpeg"), nil
	}))
	syncer.retryBase = 1
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", FBThreadKey: 222, Kind: "individual"}); err != nil {
		t.Fatal(err)
	}
	syncer.StartMediaRetry()
	files := []remoteFile{
		{ordinal: 0, url: "https://cdn.example/a.jpg", mime: "image/jpeg", kind: "image"},
		{ordinal: 1, url: "https://cdn.example/b.jpg", mime: "image/jpeg", kind: "image"},
	}
	if err := syncer.storeLightspeedMessage(ctx, 222, "mid.retry", 222, 1000, "", files); err != nil {
		t.Fatal(err)
	}
	waitFiles(t, st, "fb:live:222", "mid.retry", 2)
	waitDownload(t, st, "fb:live:222", "mid.retry", func(d store.MediaDownload) bool { return d.State == store.DownloadDone })
	waitIdle(t, syncer)
	mu.Lock()
	defer mu.Unlock()
	if hits["https://cdn.example/a.jpg"] != 1 || hits["https://cdn.example/b.jpg"] != 2 {
		t.Fatalf("retry refetched saved files: %v", hits)
	}
}
