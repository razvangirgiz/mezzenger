package store

import (
	"context"
	"testing"
)

func TestFeedOrdersByArrivalAndCursor(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "b", ID: "a", SenderID: "x", TS: 10, Text: "third", Kind: "text"},
		{ChatID: "a", ID: "z", SenderID: "x", TS: 10, Text: "second", Kind: "text"},
		{ChatID: "a", ID: "m", SenderID: "y", TS: 10, Text: "first", Kind: "text"},
		{ChatID: "a", ID: "n", SenderID: "y", TS: 11, Text: "fourth", Kind: "text"},
	}))

	all, err := s.Feed(ctx, FeedCursor{}, "", 10)
	must(t, err)
	if ids := messageIDs(all.Messages); ids != "m,z,a,n" || all.Messages[0].ChatID != "a" || all.Messages[2].ChatID != "b" {
		t.Fatalf("arrival order: %+v", all)
	}

	page, err := s.Feed(ctx, FeedCursor{}, "", 2)
	must(t, err)
	if messageIDs(page.Messages) != "a,n" || page.Messages[0].Text != "third" || page.Messages[1].TS != 11 {
		t.Fatalf("newest window: %+v", page)
	}

	after := FeedCursor{Arrival: &all.Messages[1].Sequence}
	next, err := s.Feed(ctx, after, "", 10)
	must(t, err)
	if messageIDs(next.Messages) != "m,n" || next.Messages[0].ChatID != "a" {
		t.Fatalf("after cursor: %+v", next)
	}

	tail := FeedCursor{Arrival: &page.Checkpoint}
	empty, err := s.Feed(ctx, tail, "", 10)
	must(t, err)
	if len(empty.Messages) != 0 {
		t.Fatalf("cursor at the newest message returned %+v", empty)
	}

	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "new", SenderID: "z", TS: 9, Text: "late", Kind: "text"},
		{ChatID: "a", ID: "z", SenderID: "x", TS: 10, Text: "second", Kind: "text"},
	}))
	fresh, err := s.Feed(ctx, tail, "", 10)
	must(t, err)
	if len(fresh.Messages) != 1 || fresh.Messages[0].ID != "new" || fresh.Messages[0].ChatID != "c" || fresh.Messages[0].Text != "late" {
		t.Fatalf("incremental: %+v", fresh)
	}
}

func TestFeedIndexSurvivesReopen(t *testing.T) {
	path := t.TempDir() + "/feed.db"
	s := openAt(t, path)
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version %d, want %d", version, schemaVersion)
	}
	if _, err := s.db.Exec(`DROP INDEX IF EXISTS messages_arrival; PRAGMA user_version = 4`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	var name string
	err := reopened.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'messages_arrival'`).Scan(&name)
	must(t, err)
	if name != "messages_arrival" {
		t.Fatalf("index: %q", name)
	}
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version after migration: %d", version)
	}
	// Running the migration again must leave the index in place.
	if err = addArrivalIndex(reopened.db.w); err != nil {
		t.Fatal(err)
	}
}

func TestFeedUpgradesLegacyCursorAfterRestart(t *testing.T) {
	path := t.TempDir() + "/feed.db"
	s, ctx := openAt(t, path), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "seen", TS: 10, Text: "seen", Kind: "text"},
		{ChatID: "a", ID: "waiting", TS: 20, Text: "waiting", Kind: "text"},
	}))
	// Simulate a v16 archive last opened by a release with a timestamp cursor.
	_, err := s.db.Exec(`DROP TRIGGER feed_arrivals_insert; DROP TRIGGER feed_arrivals_intent_update;
		DROP TABLE feed_arrivals; DROP TABLE workflow_state`)
	must(t, err)
	must(t, s.Close())
	s = openAt(t, path)
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "a", ID: "late", TS: 5, Text: "late", Kind: "text"}}))
	page, err := s.Feed(ctx, FeedCursor{Legacy: &FeedPosition{TS: 10, ChatID: "a", ID: "seen"}}, "", 1)
	must(t, err)
	if messageIDs(page.Messages) != "waiting" {
		t.Fatalf("legacy page: %+v", page)
	}
	seq := page.Messages[0].Sequence
	must(t, s.Close())
	s = openAt(t, path)
	page, err = s.Feed(ctx, FeedCursor{Arrival: &seq}, "", 10)
	must(t, err)
	if messageIDs(page.Messages) != "late" {
		t.Fatalf("continuation after reopening: %+v", page)
	}
}

func TestFeedPreservesSequenceWhenChatIsMerged(t *testing.T) {
	s, ctx := open(t), context.Background()
	for _, id := range []string{"from", "to"} {
		must(t, s.UpsertChat(ctx, Chat{ID: id, Kind: "individual"}))
	}
	head, err := s.Feed(ctx, FeedCursor{}, "", 10)
	must(t, err)
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "from", ID: "message", TS: 10, Text: "question?", Kind: "text"}}))
	after := FeedCursor{Arrival: &head.Checkpoint}
	before, err := s.Feed(ctx, after, "", 10)
	must(t, err)
	tx, err := s.db.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	must(t, mergeChat(ctx, tx, "from", "to", false))
	must(t, tx.Commit())
	merged, err := s.Feed(ctx, after, "", 10)
	must(t, err)
	if len(merged.Messages) != 1 || merged.Messages[0].ChatID != "to" ||
		merged.Messages[0].Sequence != before.Messages[0].Sequence {
		t.Fatalf("merge lost or re-enqueued the message: %+v", merged)
	}
}

func messageIDs(msgs []FeedMessage) string {
	out := ""
	for i, m := range msgs {
		if i > 0 {
			out += ","
		}
		out += m.ID
	}
	return out
}
