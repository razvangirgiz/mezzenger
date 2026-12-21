package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestPrivateMemoryRefresh(t *testing.T) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "archive.db")
	w, err := Open(path)
	must(err)
	defer w.Close()
	for _, id := range []string{"private", "open", "tagged"} {
		must(w.UpsertChat(ctx, Chat{ID: id, Kind: "individual", Name: id}))
	}
	must(w.UpsertChat(ctx, Chat{ID: "group", Kind: "group"}))
	must(w.UpsertContact(ctx, "secret", "Peer"))
	must(w.UpsertMessages(ctx, []Message{
		{ChatID: "private", ID: "prior", SenderID: "alias", TS: 1, Kind: "text", Text: "incoming"},
		{ChatID: "private", ID: "later", SenderID: "self", FromMe: true, TS: 3, Kind: "text", Text: "do not return"},
		{ChatID: "tagged", ID: "s", SenderID: "person", TS: 2, Kind: "text", Text: "do not return"},
		{ChatID: "group", ID: "g", SenderID: "person", TS: 3, Kind: "text", Text: "do not return"},
		{ChatID: "open", ID: "only", SenderID: "other", TS: 3, Kind: "text", Text: "test"},
		{ChatID: "open", ID: "until", SenderID: "other", TS: 4, Kind: "text", Text: "late"},
		{ChatID: "open", ID: "gone", SenderID: "other", TS: 3, Kind: "unsent", Text: "removed"},
	}))
	_, err = w.db.Exec("INSERT INTO contact_aliases(alias_id,contact_id) VALUES('alias','secret')")
	must(err)
	_, err = w.SetContactTag(ctx, "secret", "no-catchup")
	must(err)
	_, err = w.SetChatLabel(ctx, "tagged", "private")
	must(err)
	r, err := NewArchiveReader(ctx, path)
	must(err)
	out, err := r.ReadMemory(ctx, 2, 4)
	must(err)
	if len(out.Rows) != 1 || out.Rows[0].ID != "only" || out.Capped {
		t.Fatal(out)
	}
	_, err = w.SetChatLabel(ctx, "open", "private")
	must(err)
	out, err = r.ReadMemory(ctx, 2, 4)
	must(err)
	if len(out.Rows) != 0 {
		t.Fatal("stale authorization")
	}
	if _, err = r.ReadMemory(ctx, 4, 4); err == nil {
		t.Fatal("empty range")
	}
}
