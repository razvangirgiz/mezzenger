package store

import (
	"context"
	"errors"
	"testing"
)

func TestReactions(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "ana", TS: 10, Text: "salut", Kind: "text"}}))
	must(t, s.UpsertReaction(ctx, Reaction{ChatID: "c", MessageID: "m", SenderID: "ana", Emoji: "😍", TS: 20}))
	must(t, s.UpsertReaction(ctx, Reaction{ChatID: "c", MessageID: "m", SenderID: "ion", Emoji: "👍", TS: 30}))
	must(t, s.UpsertReaction(ctx, Reaction{ChatID: "c", MessageID: "m", SenderID: "ana", Emoji: "😁", TS: 40}))
	got, err := s.ReactionsForMessages(ctx, "c", []string{"m", "m", "missing"})
	must(t, err)
	if len(got["m"]) != 2 {
		t.Fatalf("reactions: %+v", got)
	}
	bySender := map[string]string{}
	for _, r := range got["m"] {
		bySender[r.SenderID] = r.Emoji
	}
	if bySender["ana"] != "😁" || bySender["ion"] != "👍" {
		t.Fatalf("reactions: %+v", got["m"])
	}
	must(t, s.UpsertReaction(ctx, Reaction{ChatID: "c", MessageID: "m", SenderID: "ana", Emoji: "😢", TS: 10}))
	got, err = s.ReactionsForMessages(ctx, "c", []string{"m"})
	must(t, err)
	for _, r := range got["m"] {
		if r.SenderID == "ana" && r.Emoji != "😁" {
			t.Fatalf("older reaction replaced a newer one: %+v", got["m"])
		}
	}
	must(t, s.DeleteReaction(ctx, "c", "m", "ana", 30))
	got, err = s.ReactionsForMessages(ctx, "c", []string{"m"})
	must(t, err)
	foundAna := false
	for _, r := range got["m"] {
		if r.SenderID == "ana" {
			foundAna = true
			if r.Emoji != "😁" {
				t.Fatalf("stale retract changed the reaction: %+v", got["m"])
			}
		}
	}
	if !foundAna {
		t.Fatalf("stale retract removed the reaction: %+v", got["m"])
	}
	must(t, s.DeleteReaction(ctx, "c", "m", "ana", 40))
	got, err = s.ReactionsForMessages(ctx, "c", []string{"m"})
	must(t, err)
	if len(got["m"]) != 1 || got["m"][0].SenderID != "ion" {
		t.Fatalf("after delete: %+v", got)
	}
	must(t, s.DeleteReaction(ctx, "c", "m", "nobody", 40))
}

func TestEditAndUnsendMessage(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "ana", TS: 10, Text: "prima", Kind: "text"}}))
	must(t, s.EditMessage(ctx, "c", "m", "a doua", 20))
	msg, err := s.Message(ctx, "c", "m")
	must(t, err)
	if msg.Text != "a doua" || msg.EditedTS != 20 {
		t.Fatalf("edited message: %+v", msg)
	}
	found, err := s.Search(ctx, SearchQuery{Text: "doua", Limit: 10})
	must(t, err)
	if len(found) != 1 || found[0].ID != "m" {
		t.Fatalf("edited text not searchable: %+v", found)
	}
	if err = s.EditMessage(ctx, "c", "missing", "x", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing edit: %v", err)
	}
	must(t, s.EditMessage(ctx, "c", "m", "veche", 15))
	msg, err = s.Message(ctx, "c", "m")
	must(t, err)
	if msg.Text != "a doua" || msg.EditedTS != 20 {
		t.Fatalf("older edit overwrote the text: %+v", msg)
	}
	must(t, s.UnsendMessage(ctx, "c", "m", 15))
	msg, err = s.Message(ctx, "c", "m")
	must(t, err)
	if msg.Text != "a doua" || msg.Kind == "unsent" {
		t.Fatalf("older unsend wiped a newer edit: %+v", msg)
	}
	must(t, s.UnsendMessage(ctx, "c", "m", 30))
	msg, err = s.Message(ctx, "c", "m")
	must(t, err)
	if msg.Kind != "unsent" || msg.Text != "" || msg.EditedTS != 30 {
		t.Fatalf("unsent message: %+v", msg)
	}
	must(t, s.EditMessage(ctx, "c", "m", "revenit", 40))
	msg, err = s.Message(ctx, "c", "m")
	must(t, err)
	if msg.Text != "revenit" || msg.Kind != "text" || msg.EditedTS != 40 {
		t.Fatalf("newer edit after unsend: %+v", msg)
	}
	if err = s.UnsendMessage(ctx, "c", "missing", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing unsend: %v", err)
	}
}

func TestSnapshotDoesNotUndoAnEditOrUnsend(t *testing.T) {
	s, ctx := open(t), context.Background()
	original := Message{ChatID: "c", ID: "m", TS: 10, Text: "original", Kind: "text", SenderID: "ana"}
	must(t, s.UpsertMessages(ctx, []Message{original}))
	must(t, s.EditMessage(ctx, "c", "m", "corectat", 20))
	original.FromMe = true
	must(t, s.UpsertMessages(ctx, []Message{original}))
	got, err := s.Message(ctx, "c", "m")
	must(t, err)
	if got.Text != "corectat" || got.EditedTS != 20 || !got.FromMe {
		t.Fatalf("snapshot overwrote a live edit or lost metadata: %+v", got)
	}
	must(t, s.UnsendMessage(ctx, "c", "m", 30))
	must(t, s.UpsertMessages(ctx, []Message{original}))
	got, err = s.Message(ctx, "c", "m")
	must(t, err)
	if got.Text != "" || got.Kind != "unsent" || got.EditedTS != 30 {
		t.Fatalf("snapshot resurrected an unsent message: %+v", got)
	}
}

func TestUpgradeClearsPreviouslyRetainedUnsentText(t *testing.T) {
	path := t.TempDir() + "/old-unsent.db"
	s, ctx := openAt(t, path), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", Text: "confidential", Kind: "text"}}))
	_, err := s.db.Exec(`DROP TRIGGER messages_invalidate_embedding;
		UPDATE messages SET kind = 'unsent' WHERE id = 'm';
		PRAGMA user_version = 17;`)
	must(t, err)
	must(t, s.Close())
	s = openAt(t, path)
	got, err := s.Message(ctx, "c", "m")
	must(t, err)
	if got.Kind != "unsent" || got.Text != "" {
		t.Fatalf("upgrade retained unsent text: %+v", got)
	}
	found, err := s.Search(ctx, SearchQuery{Text: "confidential"})
	must(t, err)
	if len(found) != 0 {
		t.Fatalf("upgrade left unsent text in search: %+v", found)
	}
}

func TestAttachment(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertAttachment(ctx, Attachment{
		ChatID: "c", MessageID: "m", Path: "/tmp/photo.jpg", Mime: "image/jpeg",
		Filename: "photo.jpg", Size: 123, Kind: "image",
	}))
	got, err := s.Attachment(ctx, "c", "m")
	must(t, err)
	if got.Path != "/tmp/photo.jpg" || got.Mime != "image/jpeg" || got.Size != 123 {
		t.Fatalf("attachment: %+v", got)
	}
	must(t, s.UpsertAttachment(ctx, Attachment{ChatID: "c", MessageID: "m", Path: "/tmp/photo2.jpg", Mime: "image/jpeg", Size: 456, Kind: "image"}))
	got, err = s.Attachment(ctx, "c", "m")
	must(t, err)
	if got.Path != "/tmp/photo2.jpg" || got.Size != 456 {
		t.Fatalf("updated attachment: %+v", got)
	}
	must(t, s.UpsertAttachment(ctx, Attachment{
		ChatID: "c", MessageID: "m", Ordinal: 1, Path: "/tmp/photo-b.jpg", Mime: "image/jpeg", Size: 789, Kind: "image",
	}))
	files, err := s.Attachments(ctx, "c", "m")
	must(t, err)
	if len(files) != 2 || files[0].Path != "/tmp/photo2.jpg" || files[1].Ordinal != 1 || files[1].Path != "/tmp/photo-b.jpg" {
		t.Fatalf("album: %+v", files)
	}
	if _, err = s.Attachment(ctx, "c", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing attachment: %v", err)
	}
}

func TestAttachmentOrdinalMigration(t *testing.T) {
	path := t.TempDir() + "/v11.db"
	s := openAt(t, path)
	ctx := context.Background()
	must(t, s.UpsertAttachment(ctx, Attachment{
		ChatID: "c", MessageID: "m", Path: "/tmp/photo.jpg", Mime: "image/jpeg", Size: 10, Kind: "image",
	}))
	if _, err := s.db.Exec(`
		CREATE TABLE attachments_v11 (
			chat_id TEXT NOT NULL,
			message_id TEXT NOT NULL,
			path TEXT NOT NULL,
			mime TEXT NOT NULL DEFAULT '',
			filename TEXT NOT NULL DEFAULT '',
			size INTEGER NOT NULL DEFAULT 0,
			kind TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (chat_id, message_id)
		);
		INSERT INTO attachments_v11 (chat_id, message_id, path, mime, filename, size, kind)
			SELECT chat_id, message_id, path, mime, filename, size, kind FROM attachments;
		DROP TABLE attachments;
		ALTER TABLE attachments_v11 RENAME TO attachments;
		PRAGMA user_version = 11;
	`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	got, err := reopened.Attachment(ctx, "c", "m")
	must(t, err)
	if got.Path != "/tmp/photo.jpg" || got.Ordinal != 0 || got.Size != 10 {
		t.Fatalf("migrated attachment: %+v", got)
	}
	must(t, reopened.UpsertAttachment(ctx, Attachment{
		ChatID: "c", MessageID: "m", Ordinal: 1, Path: "/tmp/b.jpg", Mime: "image/jpeg", Size: 4, Kind: "image",
	}))
	files, err := reopened.Attachments(ctx, "c", "m")
	must(t, err)
	if len(files) != 2 || files[0].Path != "/tmp/photo.jpg" || files[1].Path != "/tmp/b.jpg" {
		t.Fatalf("album after migration: %+v", files)
	}
}

func TestInboundMessages(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "in1", SenderID: "ana", TS: 10, Text: "a", Kind: "text"},
		{ChatID: "c", ID: "out1", SenderID: "me", FromMe: true, TS: 20, Text: "b", Kind: "text"},
		{ChatID: "c", ID: "in2", SenderID: "ana", TS: 30, Text: "c", Kind: "text"},
	}))
	got, err := s.InboundMessages(ctx, "c", 25, 10)
	must(t, err)
	if len(got) != 1 || got[0].ID != "in1" || got[0].SenderID != "ana" {
		t.Fatalf("inbound: %+v", got)
	}
	got, err = s.InboundMessages(ctx, "c", 30, 10)
	must(t, err)
	if len(got) != 2 || got[0].ID != "in2" {
		t.Fatalf("inbound newest: %+v", got)
	}
}
