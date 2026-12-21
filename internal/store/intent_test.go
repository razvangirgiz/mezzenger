package store

import (
	"context"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

type fixedClassifier struct{ label string }

func (f fixedClassifier) Classify(string) string { return f.label }

func TestMessageIntentOnWrite(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "price", SenderID: "u", TS: 10, Text: "How much is the fee?", Kind: "text"},
		{ChatID: "c", ID: "hello", SenderID: "u", TS: 20, Text: "Mulțumesc!", Kind: "text"},
	}))
	price, err := s.Message(ctx, "c", "price")
	must(t, err)
	if price.Intent != intent.Price {
		t.Fatalf("price intent: %q", price.Intent)
	}
	hello, err := s.Message(ctx, "c", "hello")
	must(t, err)
	if hello.Intent != intent.Other {
		t.Fatalf("other intent: %q", hello.Intent)
	}

	// An empty text update keeps the stored text and the stored label.
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "price", SenderID: "u", TS: 10, Kind: "text"}}))
	price, err = s.Message(ctx, "c", "price")
	must(t, err)
	if price.Text != "How much is the fee?" || price.Intent != intent.Price {
		t.Fatalf("empty update: %+v", price)
	}

	must(t, s.EditMessage(ctx, "c", "price", "Can we meet tomorrow?", 30))
	price, err = s.Message(ctx, "c", "price")
	must(t, err)
	if price.Intent != intent.Scheduling {
		t.Fatalf("edited intent: %+v", price)
	}
	must(t, s.UnsendMessage(ctx, "c", "price", 40))
	price, err = s.Message(ctx, "c", "price")
	must(t, err)
	if price.Intent != intent.Other || price.Kind != "unsent" {
		t.Fatalf("unsent intent: %+v", price)
	}
}

func TestIntentFilter(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "1", SenderID: "u", TS: 10, Text: "How much is the fee?", Kind: "text"},
		{ChatID: "a", ID: "2", SenderID: "u", TS: 20, Text: "Mulțumesc!", Kind: "text"},
		{ChatID: "b", ID: "3", SenderID: "u", TS: 30, Text: "click here for free money", Kind: "text"},
	}))

	page, err := s.Messages(ctx, MessageRange{ChatID: "a", Intent: intent.Price, Limit: 10})
	must(t, err)
	if len(page) != 1 || page[0].ID != "1" {
		t.Fatalf("messages filter: %+v", page)
	}
	found, err := s.Search(ctx, SearchQuery{Text: "the", Intent: intent.Price, Limit: 10})
	must(t, err)
	if len(found) != 1 || found[0].ID != "1" {
		t.Fatalf("search filter: %+v", found)
	}
	feed, err := s.Feed(ctx, FeedCursor{}, intent.Spam, 10)
	must(t, err)
	if len(feed.Messages) != 1 || feed.Messages[0].ID != "3" {
		t.Fatalf("feed filter: %+v", feed)
	}
	after, err := s.Feed(ctx, FeedCursor{Arrival: new(int64)}, intent.Spam, 10)
	must(t, err)
	if len(after.Messages) != 1 || after.Messages[0].ID != "3" {
		t.Fatalf("feed after cursor: %+v", after)
	}
}

func TestSetClassifier(t *testing.T) {
	s, ctx := open(t), context.Background()
	s.SetClassifier(fixedClassifier{label: intent.Spam})
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "u", TS: 10, Text: "hello", Kind: "text"}}))
	msg, err := s.Message(ctx, "c", "m")
	must(t, err)
	if msg.Intent != intent.Spam {
		t.Fatalf("custom classifier: %+v", msg)
	}

	s.SetClassifier(fixedClassifier{label: "not-a-label"})
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "n", SenderID: "u", TS: 20, Text: "hello", Kind: "text"}}))
	msg, err = s.Message(ctx, "c", "n")
	must(t, err)
	if msg.Intent != intent.Other {
		t.Fatalf("invalid label stored: %+v", msg)
	}

	s.SetClassifier(nil)
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "p", SenderID: "u", TS: 30, Text: "How much is the fee?", Kind: "text"}}))
	msg, err = s.Message(ctx, "c", "p")
	must(t, err)
	if msg.Intent != intent.Price {
		t.Fatalf("nil classifier: %+v", msg)
	}
}

func TestIntentBackfillOnUpgrade(t *testing.T) {
	path := t.TempDir() + "/intent.db"
	s := openAt(t, path)
	if _, err := s.db.Exec(`
		INSERT INTO messages (chat_id, id, sender_id, from_me, ts, text, text_folded, kind, intent)
		VALUES ('c', 'old', 'u', 0, 10, 'How much is the fee?', 'how much is the fee', 'text', ''),
		       ('c', 'kept', 'u', 0, 20, 'How much is the fee?', 'how much is the fee', 'text', 'spam');
		PRAGMA user_version = 6`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	old, err := reopened.Message(context.Background(), "c", "old")
	must(t, err)
	if old.Intent != intent.Price {
		t.Fatalf("backfill: %+v", old)
	}
	kept, err := reopened.Message(context.Background(), "c", "kept")
	must(t, err)
	if kept.Intent != intent.Spam {
		t.Fatalf("non-empty intent rewritten: %+v", kept)
	}
	if err = addIntent(reopened.db.w); err != nil {
		t.Fatal(err)
	}
	kept, err = reopened.Message(context.Background(), "c", "kept")
	must(t, err)
	if kept.Intent != intent.Spam {
		t.Fatalf("second backfill rewrote intent: %+v", kept)
	}
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version: %d", version)
	}
}
