package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestChatLabels(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", LastActivity: 300, LastRead: 0}))
	must(t, s.UpsertChat(ctx, Chat{ID: "b", Kind: "group", Name: "Grup", LastActivity: 200, LastRead: 200}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "1", SenderID: "ana", TS: 300, Text: "nou", Kind: "text"},
		{ChatID: "b", ID: "1", SenderID: "mihai", TS: 200, Text: "citit", Kind: "text"},
	}))

	labels, err := s.SetChatLabel(ctx, "a", "  Adopters ")
	must(t, err)
	if strings.Join(labels, ",") != "adopters" {
		t.Fatalf("set: %v", labels)
	}
	labels, err = s.SetChatLabel(ctx, "a", "adopters")
	must(t, err)
	if strings.Join(labels, ",") != "adopters" {
		t.Fatalf("idempotent set: %v", labels)
	}
	labels, err = s.SetChatLabel(ctx, "a", "hot leads")
	must(t, err)
	if strings.Join(labels, ",") != "adopters,hot-leads" {
		t.Fatalf("second label: %v", labels)
	}
	labels, err = s.SetChatLabel(ctx, "b", "leads")
	must(t, err)
	if strings.Join(labels, ",") != "leads" {
		t.Fatalf("group label: %v", labels)
	}

	labeled, err := s.ListChats(ctx, "all", "adopters", ChatCursor{}, 10)
	must(t, err)
	if ids(labeled) != "a" || strings.Join(labeled[0].Labels, ",") != "adopters,hot-leads" {
		t.Fatalf("label filter: %+v", labeled)
	}
	both, err := s.ListChats(ctx, "unread", "adopters", ChatCursor{}, 10)
	must(t, err)
	if ids(both) != "a" {
		t.Fatalf("unread and label: %s", ids(both))
	}
	none, err := s.ListChats(ctx, "groups", "adopters", ChatCursor{}, 10)
	must(t, err)
	if len(none) != 0 {
		t.Fatalf("group filter should exclude the individual chat: %+v", none)
	}

	labels, err = s.RemoveChatLabel(ctx, "a", "missing")
	must(t, err)
	if strings.Join(labels, ",") != "adopters,hot-leads" {
		t.Fatalf("remove missing: %v", labels)
	}
	labels, err = s.RemoveChatLabel(ctx, "a", "Adopters")
	must(t, err)
	if strings.Join(labels, ",") != "hot-leads" {
		t.Fatalf("removed: %v", labels)
	}

	if _, err = s.SetChatLabel(ctx, "missing", "adopters"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing chat: %v", err)
	}
	if _, err = s.SetChatLabel(ctx, "a", "has space!"); err == nil {
		t.Fatal("punctuation accepted")
	}
	if _, err = s.SetChatLabel(ctx, "a", "   "); err == nil {
		t.Fatal("empty label accepted")
	}
	if _, err = NormalizeLabel(strings.Repeat("a", 33)); err == nil {
		t.Fatal("long label accepted")
	}
}

func TestChatLabelsMigrationIsIdempotent(t *testing.T) {
	path := t.TempDir() + "/labels.db"
	s := openAt(t, path)
	if _, err := s.db.Exec(`DROP TABLE chat_labels; PRAGMA user_version = 7`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())
	reopened := openAt(t, path)
	ctx := context.Background()
	must(t, reopened.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", LastActivity: 1}))
	labels, err := reopened.SetChatLabel(ctx, "a", "personal")
	must(t, err)
	if strings.Join(labels, ",") != "personal" {
		t.Fatalf("after upgrade: %v", labels)
	}
	if err = addChatLabels(reopened.db.w); err != nil {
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
