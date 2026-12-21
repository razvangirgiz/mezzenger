package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// Files added to a download bump its version: an attempt for the older
// version can neither finish nor fail the row, and a done row is reopened.
func TestMergeDownloadVersions(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	merge := func(payload string, added bool) (bool, int64) {
		t.Helper()
		started, version, err := s.MergeDownload(ctx, "c", "m", "inbox", 777, func(*MediaDownload) ([]byte, bool, error) {
			return []byte(payload), added, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return started, version
	}
	if started, v := merge("a", false); !started || v != 1 {
		t.Fatalf("new row: started=%v v=%d", started, v)
	}
	if ok, err := s.FailDownload(ctx, "c", "m", 1, DownloadPending, "timeout", 9999); err != nil || !ok {
		t.Fatalf("fail current version: %v %v", ok, err)
	}
	// A fresher URL for the same file bumps the version, so the attempt
	// still running with the old URL cannot mark the row expired, and a new
	// attempt starts with the new URL. The attempt count is kept.
	if started, v := merge("a2", false); !started || v != 2 {
		t.Fatalf("refresh: started=%v v=%d", started, v)
	}
	if d, _ := s.Download(ctx, "c", "m"); string(d.Payload) != "a2" || d.Attempts != 1 || d.NextAttempt != 777 || d.State != DownloadPending {
		t.Fatalf("refreshed row: %+v", d)
	}
	if ok, _ := s.FailDownload(ctx, "c", "m", 1, DownloadExpired, "403", 0); ok {
		t.Fatal("an attempt with the old URL expired the refreshed row")
	}
	// The same payload again changes nothing.
	if started, v := merge("a2", false); started || v != 2 {
		t.Fatalf("same payload: started=%v v=%d", started, v)
	}
	// A new file: version 3, pending now, attempts reset.
	if started, v := merge("a2+b", true); !started || v != 3 {
		t.Fatalf("added: started=%v v=%d", started, v)
	}
	d, _ := s.Download(ctx, "c", "m")
	if d.Version != 3 || d.Attempts != 0 || d.NextAttempt != 777 || d.LastError != "" || d.State != DownloadPending {
		t.Fatalf("added row: %+v", d)
	}
	// The attempt that downloaded version 2 cannot close version 3.
	if ok, err := s.FinishDownload(ctx, "c", "m", 2); err != nil || ok {
		t.Fatalf("old version finished the row: %v %v", ok, err)
	}
	if ok, _ := s.FailDownload(ctx, "c", "m", 2, DownloadFailed, "x", 0); ok {
		t.Fatal("old version failed the row")
	}
	if d, _ = s.Download(ctx, "c", "m"); d.State != DownloadPending || string(d.Payload) != "a2+b" {
		t.Fatalf("old attempt changed the row: %+v", d)
	}
	if ok, err := s.FinishDownload(ctx, "c", "m", 3); err != nil || !ok {
		t.Fatalf("current version not finished: %v %v", ok, err)
	}
	// Done: a replay of known files leaves it alone, a new file reopens it.
	if started, _ := merge("b", false); started {
		t.Fatal("replay restarted a done row")
	}
	if d, _ = s.Download(ctx, "c", "m"); d.State != DownloadDone || len(d.Payload) != 0 {
		t.Fatalf("replay touched a done row: %+v", d)
	}
	if started, v := merge("c", true); !started || v != 4 {
		t.Fatalf("new file after done: started=%v v=%d", started, v)
	}
	if d, _ = s.Download(ctx, "c", "m"); d.State != DownloadPending || string(d.Payload) != "c" {
		t.Fatalf("reopened row: %+v", d)
	}
}

// A fresher URL brings an expired download back with a new attempt; a failed
// one (too large, bad hash) only keeps the new payload, with a new version.
func TestMergeDownloadRefreshExpiredAndFailed(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, id := range []string{"exp", "fail"} {
		if _, _, err := s.MergeDownload(ctx, "c", id, "inbox", 0, func(*MediaDownload) ([]byte, bool, error) {
			return []byte("old"), false, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := s.FailDownload(ctx, "c", "exp", 1, DownloadExpired, "403", 0); !ok {
		t.Fatal("expire")
	}
	if ok, _ := s.FailDownload(ctx, "c", "fail", 1, DownloadFailed, "too large", 0); !ok {
		t.Fatal("fail")
	}
	before, _ := s.Download(ctx, "c", "fail")
	refresh := func(id string) (bool, int64) {
		started, v, err := s.MergeDownload(ctx, "c", id, "inbox", 555, func(*MediaDownload) ([]byte, bool, error) {
			return []byte("new"), false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return started, v
	}
	if started, v := refresh("exp"); !started || v != 2 {
		t.Fatalf("expired refresh: started=%v v=%d", started, v)
	}
	if d, _ := s.Download(ctx, "c", "exp"); d.State != DownloadPending || d.Attempts != 0 || d.NextAttempt != 555 || string(d.Payload) != "new" {
		t.Fatalf("expired row after refresh: %+v", d)
	}
	if started, v := refresh("fail"); started || v != 2 {
		t.Fatalf("failed refresh: started=%v v=%d", started, v)
	}
	if d, _ := s.Download(ctx, "c", "fail"); d.State != DownloadFailed || d.Attempts != 1 || d.Updated != before.Updated || string(d.Payload) != "new" || d.Version != 2 {
		t.Fatalf("failed row after refresh: %+v", d)
	}
}

// A replay after the retention purge does not bring back the cleared keys
// or URLs, nor make the row fetchable again; neither does a replay of a row
// past the retention window that the purge has not reached yet.
func TestReplayAfterPurgeKeepsPayloadCleared(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, id := range []string{"purged", "stale", "recent"} {
		if _, err := s.QueueDownload(ctx, "c", id, "inbox", []byte("old-url"), 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.FailDownload(ctx, "c", id, 1, DownloadExpired, "gone", 0); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-8 * 24 * time.Hour).UnixMilli()
	if _, err := s.db.Exec(`UPDATE media_downloads SET updated_at = ? WHERE message_id = 'purged'`, old); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ClearStalePayloads(ctx, time.Now().Add(-PayloadRetention).UnixMilli()); err != nil || n != 1 {
		t.Fatalf("purge: %d %v", n, err)
	}
	// "stale" passes the window after the purge ran.
	if _, err := s.db.Exec(`UPDATE media_downloads SET updated_at = ? WHERE message_id = 'stale'`, old); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"purged", "stale", "recent"} {
		if _, err := s.QueueDownload(ctx, "c", id, "inbox", []byte("new-url"), 0); err != nil {
			t.Fatal(err)
		}
		called := false
		started, _, err := s.MergeDownload(ctx, "c", id, "inbox", 0, func(*MediaDownload) ([]byte, bool, error) {
			called = true
			return []byte("new-url"), false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if id != "recent" && (called || started) {
			t.Fatalf("%s: merge ran on a row past retention", id)
		}
	}
	want := map[string]string{"purged": "", "stale": "old-url", "recent": "new-url"}
	for id, payload := range want {
		d, _ := s.Download(ctx, "c", id)
		if string(d.Payload) != payload || d.State != DownloadExpired {
			t.Fatalf("%s: %+v, want payload %q", id, d, payload)
		}
	}
	// The next purge clears stale; only the recent row can be retried.
	if n, err := s.ClearStalePayloads(ctx, time.Now().Add(-PayloadRetention).UnixMilli()); err != nil || n != 1 {
		t.Fatalf("second purge: %d %v", n, err)
	}
	if n, _ := s.RequeueDownloads(ctx, true); n != 1 {
		t.Fatalf("requeued %d rows, want only the recent one", n)
	}
	if d, _ := s.Download(ctx, "c", "purged"); d.State != DownloadExpired || len(d.Payload) != 0 {
		t.Fatalf("purged row revived: %+v", d)
	}
}

// A media_downloads table created by an earlier build of migration 17
// (without the version column) gets the column; its rows start at 1. That
// build already set user_version to 17, which is the state real databases
// are in; 16 covers a copy whose version was never bumped.
func TestMigration17AddsVersionToEarlierTable(t *testing.T) {
	for _, start := range []int{17, 16} {
		t.Run(fmt.Sprintf("user_version_%d", start), func(t *testing.T) {
			migrateEarlierTable(t, start)
		})
	}
}

func migrateEarlierTable(t *testing.T, start int) {
	path := filepath.Join(t.TempDir(), "a.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Rebuild the table the way the earlier build created it.
	if _, err = s.db.Exec(fmt.Sprintf(`
		DROP TABLE media_downloads;
		CREATE TABLE media_downloads (
			chat_id TEXT NOT NULL, message_id TEXT NOT NULL, source TEXT NOT NULL, payload BLOB NOT NULL,
			state TEXT NOT NULL DEFAULT 'pending', attempts INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '', next_attempt INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (chat_id, message_id));
		CREATE INDEX media_downloads_due ON media_downloads(state, next_attempt);
		INSERT INTO media_downloads (chat_id, message_id, source, payload, created_at, updated_at) VALUES ('c', 'm', 'e2ee', x'01', 1, 1);
		PRAGMA user_version = %d`, start)); err != nil {
		t.Fatal(err)
	}
	if has, _ := hasColumn(s.db.w, "media_downloads", "version"); has {
		t.Fatal("setup: the earlier table already has version")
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
	d, err := reopened.Download(context.Background(), "c", "m")
	if err != nil || d.Version != 1 || d.State != DownloadPending || len(d.Payload) != 1 {
		t.Fatalf("migrated row: %+v %v", d, err)
	}
	if ok, err := reopened.FinishDownload(context.Background(), "c", "m", 1); err != nil || !ok {
		t.Fatalf("finish migrated row: %v %v", ok, err)
	}
	// Running the migration again changes nothing.
	if err = addMediaDownloads(reopened.db.w); err != nil {
		t.Fatal(err)
	}
}
