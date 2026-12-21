package store

import (
	"context"
	"testing"
)

func TestUpsertContactSkipsUsernamePlaceholder(t *testing.T) {
	s, ctx := open(t), context.Background()
	if err := s.UpsertContact(ctx, "fbp:500000001", "username"); err != nil {
		t.Fatal(err)
	}
	if got := s.ContactName(ctx, "fbp:500000001"); got != "" {
		t.Fatalf("placeholder was stored: %q", got)
	}
	if err := s.UpsertContact(ctx, "fbp:500000001", "500000001"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertContact(ctx, "fbp:500000001", "USERNAME"); err != nil {
		t.Fatal(err)
	}
	if got := s.ContactName(ctx, "fbp:500000001"); got != "500000001" {
		t.Fatalf("id fallback: %q", got)
	}
	if err := s.UpsertContact(ctx, "fbp:500000001", "Clara Dunn"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertContact(ctx, "fbp:500000001", "500000001"); err != nil {
		t.Fatal(err)
	}
	if got := s.ContactName(ctx, "fbp:500000001"); got != "Clara Dunn" {
		t.Fatalf("real name was replaced: %q", got)
	}
}

func TestImproveChatNameReplacesPlaceholderOnly(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{
		ID: "fb:live:500000001", Kind: "individual", Name: "username", FBThreadKey: 500000001,
	}))
	must(t, s.ImproveChatName(ctx, "fb:live:500000001", "username"))
	chat, err := s.Chat(ctx, "fb:live:500000001")
	must(t, err)
	if chat.Name != "username" {
		t.Fatalf("username should stay until a better name arrives: %q", chat.Name)
	}
	must(t, s.ImproveChatName(ctx, "fb:live:500000001", "500000001"))
	chat, err = s.Chat(ctx, "fb:live:500000001")
	must(t, err)
	if chat.Name != "500000001" {
		t.Fatalf("id fallback: %q", chat.Name)
	}
	must(t, s.ImproveChatName(ctx, "fb:live:500000001", "Clara Dunn"))
	must(t, s.ImproveChatName(ctx, "fb:live:500000001", "500000001"))
	chat, err = s.Chat(ctx, "fb:live:500000001")
	must(t, err)
	if chat.Name != "Clara Dunn" {
		t.Fatalf("real name was replaced: %q", chat.Name)
	}

	ids, err := s.PlaceholderLiveUserIDs(ctx)
	must(t, err)
	if len(ids) != 0 {
		t.Fatalf("named chat still listed: %v", ids)
	}
}

func TestUsernamePlaceholderMigration(t *testing.T) {
	path := t.TempDir() + "/names.db"
	s := openAt(t, path)
	ctx := context.Background()
	must(t, s.UpsertChat(ctx, Chat{
		ID: "fb:live:500000001", Kind: "individual", Name: "Clara Dunn", FBThreadKey: 500000001,
	}))
	if _, err := s.db.Exec(`
		UPDATE chats SET name = 'username' WHERE id = 'fb:live:500000001';
		INSERT INTO contacts (id, name) VALUES ('fbp:500000001', 'Username');
		INSERT INTO chats (id, fb_thread_key, live_jid, kind, encrypted, name, last_activity, last_read, snippet)
			VALUES ('fb:live:group:999@g.us', 0, '999@g.us', 'group', 0, 'Group: username', 0, 0, '');
		INSERT INTO chats (id, kind, name) VALUES ('fb:inbox/ana', 'individual', 'username');
		PRAGMA user_version = 8`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	chat, err := reopened.Chat(ctx, "fb:live:500000001")
	must(t, err)
	if chat.Name != "500000001" {
		t.Fatalf("live chat: %q", chat.Name)
	}
	if got := reopened.ContactName(ctx, "fbp:500000001"); got != "500000001" {
		t.Fatalf("contact: %q", got)
	}
	group, err := reopened.Chat(ctx, "fb:live:group:999@g.us")
	must(t, err)
	if group.Name != "Group 999" {
		t.Fatalf("group: %q", group.Name)
	}
	archive, err := reopened.Chat(ctx, "fb:inbox/ana")
	must(t, err)
	if archive.Name != "username" {
		t.Fatalf("archive chat was rewritten: %q", archive.Name)
	}
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version %d, want %d", version, schemaVersion)
	}
}
