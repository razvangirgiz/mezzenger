package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestDownloadQueueLifecycle(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if _, err := s.QueueDownload(ctx, "c", "m1", "e2ee", []byte("keys"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueueDownload(ctx, "c", "m2", "inbox", []byte("urls"), 0); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	due, err := s.DueDownloads(ctx, now, 10)
	if err != nil || len(due) != 2 || string(due[0].Payload) == "" {
		t.Fatalf("due: %+v %v", due, err)
	}
	if err = s.LeaseDownload(ctx, "c", "m1", now+60_000); err != nil {
		t.Fatal(err)
	}
	if due, _ = s.DueDownloads(ctx, now, 10); len(due) != 1 || due[0].MessageID != "m2" {
		t.Fatalf("leased row is due again: %+v", due)
	}
	if _, err = s.FailDownload(ctx, "c", "m2", 1, DownloadPending, "timeout", now+5_000); err != nil {
		t.Fatal(err)
	}
	if next, _ := s.NextDownloadDue(ctx); next != now+5_000 {
		t.Fatalf("next due %d", next)
	}
	d, err := s.Download(ctx, "c", "m2")
	if err != nil || d.Attempts != 1 || d.LastError != "timeout" || d.State != DownloadPending {
		t.Fatalf("after failure: %+v %v", d, err)
	}
	if _, err = s.FinishDownload(ctx, "c", "m1", 1); err != nil {
		t.Fatal(err)
	}
	if d, _ = s.Download(ctx, "c", "m1"); d.State != DownloadDone || len(d.Payload) != 0 {
		t.Fatalf("done row keeps its payload: %+v", d)
	}
	// A failure after done does not undo it.
	if _, err = s.FailDownload(ctx, "c", "m1", 1, DownloadFailed, "late", 0); err != nil {
		t.Fatal(err)
	}
	if d, _ = s.Download(ctx, "c", "m1"); d.State != DownloadDone {
		t.Fatalf("late failure overwrote done: %+v", d)
	}
	if _, err = s.FailDownload(ctx, "c", "m2", 1, DownloadExpired, "gone", 0); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.RequeueDownloads(ctx, false); n != 0 {
		t.Fatalf("expired requeued without -expired: %d", n)
	}
	if n, _ := s.RequeueDownloads(ctx, true); n != 1 {
		t.Fatalf("requeue with expired: %d", n)
	}
	if d, _ = s.Download(ctx, "c", "m2"); d.State != DownloadPending || d.Attempts != 0 || d.NextAttempt != 0 {
		t.Fatalf("requeued row: %+v", d)
	}
	counts, err := s.DownloadCounts(ctx)
	if err != nil || counts[DownloadPending] != 1 || counts[DownloadDone] != 1 {
		t.Fatalf("counts %v %v", counts, err)
	}
	if _, err = s.Download(ctx, "c", "none"); err != ErrNotFound {
		t.Fatalf("missing row: %v", err)
	}
	if _, err = s.QueueDownload(ctx, "c", "m3", "e2ee", nil, 0); err == nil {
		t.Fatal("empty payload accepted")
	}
}

func TestMigration17AddsDownloadsToOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`DROP TABLE media_downloads; PRAGMA user_version = 16`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("version %d %v", version, err)
	}
	if _, err = reopened.QueueDownload(context.Background(), "c", "m", "e2ee", []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
}

// The inbox is replayed on every start: queueing a known message again must
// not redo a finished download or undo a give-up. Only the URLs are fresher.
func TestQueueDownloadAgainKeepsState(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	queue := func(id, payload string) bool {
		t.Helper()
		started, err := s.QueueDownload(ctx, "c", id, "inbox", []byte(payload), 0)
		if err != nil {
			t.Fatal(err)
		}
		return started
	}
	if !queue("done", "u1") || !queue("failed", "u1") || !queue("expired", "u1") || !queue("pending", "u1") {
		t.Fatal("a new row did not report a start")
	}
	if _, err := s.FinishDownload(ctx, "c", "done", 1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.FailDownload(ctx, "c", "failed", 1, DownloadPending, "reset", 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.FailDownload(ctx, "c", "failed", 1, DownloadFailed, "gave up", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FailDownload(ctx, "c", "expired", 1, DownloadExpired, "gone", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FailDownload(ctx, "c", "pending", 1, DownloadPending, "timeout", 12345); err != nil {
		t.Fatal(err)
	}
	before := map[string]MediaDownload{}
	for _, id := range []string{"done", "failed", "expired", "pending"} {
		before[id], _ = s.Download(ctx, "c", id)
		if queue(id, "u2") {
			t.Fatalf("%s: known row reported a start", id)
		}
	}
	for id, b := range before {
		d, err := s.Download(ctx, "c", id)
		if err != nil {
			t.Fatal(err)
		}
		if d.State != b.State || d.Attempts != b.Attempts || d.NextAttempt != b.NextAttempt || d.LastError != b.LastError || d.Updated != b.Updated {
			t.Fatalf("%s changed: %+v -> %+v", id, b, d)
		}
		want := "u2"
		if id == "done" {
			want = ""
		}
		if string(d.Payload) != want {
			t.Fatalf("%s payload %q, want %q", id, d.Payload, want)
		}
	}
}

func TestClearStalePayloads(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, id := range []string{"failed", "expired", "pending", "fresh"} {
		if _, err := s.QueueDownload(ctx, "c", id, "inbox", []byte("url"), 0); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = s.FailDownload(ctx, "c", "failed", 1, DownloadFailed, "x", 0)
	_, _ = s.FailDownload(ctx, "c", "expired", 1, DownloadExpired, "x", 0)
	_, _ = s.FailDownload(ctx, "c", "fresh", 1, DownloadFailed, "x", 0)
	old := time.Now().Add(-8 * 24 * time.Hour).UnixMilli()
	if _, err := s.db.Exec(`UPDATE media_downloads SET updated_at = ? WHERE message_id != 'fresh'`, old); err != nil {
		t.Fatal(err)
	}
	n, err := s.ClearStalePayloads(ctx, time.Now().Add(-PayloadRetention).UnixMilli())
	if err != nil || n != 2 {
		t.Fatalf("cleared %d %v", n, err)
	}
	for id, want := range map[string]int{"failed": 0, "expired": 0, "pending": 3, "fresh": 3} {
		if d, _ := s.Download(ctx, "c", id); len(d.Payload) != want {
			t.Fatalf("%s payload %q", id, d.Payload)
		}
	}
	// A cleared row cannot be fetched, so retry-media leaves it alone.
	if n, _ := s.RequeueDownloads(ctx, true); n != 1 {
		t.Fatalf("requeued %d, want only the fresh row", n)
	}
}
