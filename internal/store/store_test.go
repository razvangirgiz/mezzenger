package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()
	return openAt(t, filepath.Join(t.TempDir(), "test.db"))
}

func openAt(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestUpsertChatKeepsKnownValues(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "1", Kind: "individual", Name: "Ana", LastActivity: 200, Snippet: "nou"}))
	must(t, s.UpsertChat(ctx, Chat{ID: "1", Kind: "individual", LastActivity: 100, Snippet: "vechi"}))
	c, err := s.Chat(ctx, "1")
	must(t, err)
	if c.Name != "Ana" || c.LastActivity != 200 || c.Snippet != "nou" {
		t.Fatalf("an older or emptier update overwrote the chat: %+v", c)
	}
}

func TestChatNameAndSnippetFallBack(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "42", Kind: "individual", Encrypted: true, LastActivity: 100}))
	must(t, s.UpsertContact(ctx, "42", "Zsófia"))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "42", ID: "a", SenderID: "42", TS: 150, Text: "salut", Kind: "text"}}))
	c, err := s.Chat(ctx, "42")
	must(t, err)
	if c.Name != "Zsófia" || c.Snippet != "salut" || c.LastActivity != 150 {
		t.Fatalf("name, snippet or activity not filled from contact and messages: %+v", c)
	}
}

func TestListChatsOrderFilterCursor(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", LastActivity: 300, LastRead: 100}))
	must(t, s.UpsertChat(ctx, Chat{ID: "b", Kind: "group", Name: "Grup", LastActivity: 200, LastRead: 200}))
	must(t, s.UpsertChat(ctx, Chat{ID: "c", Kind: "individual", LastActivity: 100, LastRead: 100}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "1", SenderID: "ana", TS: 300, Text: "nou", Kind: "text"},
		{ChatID: "b", ID: "1", SenderID: "mihai", TS: 200, Text: "citit", Kind: "text"},
		{ChatID: "c", ID: "1", SenderID: "ana", TS: 100, Text: "citit", Kind: "text"},
	}))

	all, err := s.ListChats(ctx, "all", "", ChatCursor{}, 10)
	must(t, err)
	if ids(all) != "abc" {
		t.Fatalf("order: %s", ids(all))
	}
	page, err := s.ListChats(ctx, "all", "", ChatCursor{LastActivity: 300, ID: "a"}, 10)
	must(t, err)
	if ids(page) != "bc" {
		t.Fatalf("cursor: %s", ids(page))
	}
	unread, err := s.ListChats(ctx, "unread", "", ChatCursor{}, 10)
	must(t, err)
	if ids(unread) != "a" || unread[0].UnreadMessages != 1 {
		t.Fatalf("unread: %s %+v", ids(unread), unread)
	}
	groups, err := s.ListChats(ctx, "groups", "", ChatCursor{}, 10)
	must(t, err)
	if ids(groups) != "b" {
		t.Fatalf("groups: %s", ids(groups))
	}
}

func TestMessagesPageOldestFirst(t *testing.T) {
	s, ctx := open(t), context.Background()
	var msgs []Message
	for i, txt := range []string{"unu", "doi", "trei", "patru"} {
		msgs = append(msgs, Message{ChatID: "c", ID: txt, SenderID: "x", TS: int64(i+1) * 10, Text: txt, Kind: "text"})
	}
	must(t, s.UpsertMessages(ctx, msgs))
	got, err := s.Messages(ctx, MessageRange{ChatID: "c", Limit: 2})
	must(t, err)
	if len(got) != 2 || got[0].Text != "trei" || got[1].Text != "patru" {
		t.Fatalf("newest page, oldest first: %+v", got)
	}
	older, err := s.Messages(ctx, MessageRange{ChatID: "c", Before: MessageCursor{TS: got[0].TS, ID: got[0].ID}, Limit: 10})
	must(t, err)
	if len(older) != 2 || older[0].Text != "unu" {
		t.Fatalf("older page: %+v", older)
	}
	oldest, err := s.OldestTS(ctx, "c")
	must(t, err)
	if oldest != 10 {
		t.Fatalf("oldest: %d", oldest)
	}
}

func TestUpsertMessageKeepsTextAndReindexes(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "x", TS: 1, Text: "prima varianta", Kind: "text"}}))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "x", TS: 1, Text: "", Kind: "text"}}))
	got, err := s.Search(ctx, SearchQuery{Text: "prima", Limit: 10})
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("an empty update erased the text: %+v", got)
	}
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "x", TS: 1, Text: "textul editat", Kind: "text"}}))
	if got, _ = s.Search(ctx, SearchQuery{Text: "prima", Limit: 10}); len(got) != 0 {
		t.Fatalf("the old text is still indexed: %+v", got)
	}
	if got, _ = s.Search(ctx, SearchQuery{Text: "editat", Limit: 10}); len(got) != 1 {
		t.Fatalf("the edit is not indexed: %+v", got)
	}
}

func TestSearchIgnoresCaseAndDiacritics(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "1", SenderID: "x", TS: 10, Text: "Mâine plecăm spre Brașov", Kind: "text"},
		{ChatID: "b", ID: "2", SenderID: "x", TS: 20, Text: "Factura e în mail", Kind: "text"},
		{ChatID: "a", ID: "3", SenderID: "x", TS: 30, Text: "ok la 9", Kind: "text"},
	}))
	cases := []struct {
		q    string
		want string
	}{
		{"brasov", "1"},
		{"MAINE plecam", "1"},
		{"factură", "2"},
		{"ok 9", "3"}, // words under three characters fall back to LIKE
	}
	for _, c := range cases {
		got, err := s.Search(ctx, SearchQuery{Text: c.q, Limit: 10})
		must(t, err)
		if len(got) != 1 || got[0].ID != c.want {
			t.Fatalf("%q: got %+v, want message %s", c.q, got, c.want)
		}
	}
	got, err := s.Search(ctx, SearchQuery{Text: "brasov", ChatID: "b", Limit: 10})
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("chat filter ignored: %+v", got)
	}
	got, err = s.Search(ctx, SearchQuery{Text: "100%_", Limit: 10})
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("LIKE wildcards were not escaped: %+v", got)
	}
}

func TestFindContacts(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "1", "Szabó Zsófia-Anna"))
	must(t, s.UpsertContact(ctx, "2", "Monica Pop"))
	must(t, s.UpsertChat(ctx, Chat{ID: "1", Kind: "individual"}))
	must(t, s.UpsertChat(ctx, Chat{ID: "g", Kind: "group", Name: "Transport Zsofia"}))
	got, err := s.FindContacts(ctx, "zsofia", 10)
	must(t, err)
	if len(got) != 2 || got[0].ID != "1" || got[0].ChatID != "1" || got[0].Kind != "contact" ||
		got[1].ID != "g" || got[1].Kind != "group" {
		t.Fatalf("got %+v", got)
	}
}

func TestFindContactsExcludesSelf(t *testing.T) {
	s, ctx := open(t), context.Background()
	for _, owner := range []string{"fbp:100000000000088", "p:sam-rivers"} {
		must(t, s.UpsertContact(ctx, owner, "Sam Rivers"))
		for i, person := range []string{"Beatrice", "Florence"} {
			contactID := owner + ":" + person
			chatID := "chat:" + contactID
			must(t, s.UpsertContact(ctx, contactID, person))
			must(t, s.UpsertChat(ctx, Chat{ID: chatID, Kind: "individual", LastActivity: int64(i + 1)}))
			must(t, s.UpsertParticipants(ctx, chatID, []Contact{
				{ID: owner, Name: "Sam Rivers"},
				{ID: contactID, Name: person},
			}))
			must(t, s.UpsertMessages(ctx, []Message{
				{ChatID: chatID, ID: "outgoing", SenderID: owner, FromMe: true, TS: int64(i + 1), Text: "Hello", Kind: "text"},
			}))
		}
	}
	got, err := s.FindContacts(ctx, "Sam Rivers", 10)
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("owner must not resolve to someone else's conversation: %+v", got)
	}
	for _, person := range []string{"Beatrice", "Florence"} {
		got, err = s.FindContacts(ctx, person, 10)
		must(t, err)
		if len(got) != 2 {
			t.Fatalf("missing regular contacts for %s: %+v", person, got)
		}
		for _, c := range got {
			if c.ChatID != "chat:"+c.ID {
				t.Fatalf("regular contact resolved to the wrong chat: %+v", c)
			}
		}
	}
}

func TestFindContactsSelfLookupError(t *testing.T) {
	s := open(t)
	must(t, s.Close())
	if _, err := s.FindContacts(context.Background(), "Sam", 10); err == nil {
		t.Fatal("expected an error for a closed store")
	}
}

func TestChatIDForThreadKey(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "100005", FBThreadKey: 2868, Kind: "individual", Encrypted: true}))
	id, err := s.ChatIDForThreadKey(ctx, 2868)
	must(t, err)
	if id != "100005" {
		t.Fatalf("mapped: %s", id)
	}
	if id, _ = s.ChatIDForThreadKey(ctx, 77); id != "77" {
		t.Fatalf("unknown key: %s", id)
	}
}

func TestChatMissing(t *testing.T) {
	s, ctx := open(t), context.Background()
	c, err := s.Chat(ctx, "nope")
	if c != nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("Chat on a missing id returned %v, %v", c, err)
	}
}

func TestUnreadIncludesChatNobodyOpened(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "new", Kind: "individual", LastActivity: 500}))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "new", ID: "1", SenderID: "ana", TS: 500, Text: "salut", Kind: "text"}}))
	c, err := s.Chat(ctx, "new")
	must(t, err)
	if !c.Unread() || c.UnreadMessages != 1 {
		t.Fatalf("a chat with an unread message and no read marker is not unread: %+v", c)
	}
	unread, err := s.ListChats(ctx, "unread", "", ChatCursor{}, 10)
	must(t, err)
	if ids(unread) != "new" {
		t.Fatalf("unread filter: %s", ids(unread))
	}
}

func TestMarkRead(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "1", Kind: "individual", LastActivity: 300}))
	must(t, s.MarkRead(ctx, "1", 300))
	c, err := s.Chat(ctx, "1")
	must(t, err)
	if c.Unread() {
		t.Fatalf("still unread after MarkRead: %+v", c)
	}
	must(t, s.MarkRead(ctx, "1", 100)) // never moves backwards
	c, err = s.Chat(ctx, "1")
	must(t, err)
	if c.LastRead != 300 {
		t.Fatalf("last_read moved backwards: %d", c.LastRead)
	}
	if err = s.MarkRead(ctx, "missing", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MarkRead on a missing chat: %v", err)
	}
}

func TestSearchShortWordsFoldDiacritics(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "1", SenderID: "x", TS: 10, Text: "ne vedem în mai", Kind: "text"},
		{ChatID: "a", ID: "2", SenderID: "x", TS: 20, Text: "Și eu merg", Kind: "text"},
	}))
	cases := map[string]string{"în": "1", "IN": "1", "ȘI": "2", "și": "2"}
	for q, want := range cases {
		got, err := s.Search(ctx, SearchQuery{Text: q, Limit: 10})
		must(t, err)
		if len(got) != 1 || got[0].ID != want {
			t.Fatalf("%q: got %+v, want message %s", q, got, want)
		}
	}
}

func TestSearchLimitsAreClamped(t *testing.T) {
	s, ctx := open(t), context.Background()
	var msgs []Message
	for i := 0; i < 60; i++ {
		msgs = append(msgs, Message{ChatID: "c", ID: fmt.Sprint(i), SenderID: "x", TS: int64(i + 1), Text: "acelasi text", Kind: "text"})
	}
	must(t, s.UpsertMessages(ctx, msgs))
	for _, limit := range []int{-1, 0, 1000} {
		got, err := s.Search(ctx, SearchQuery{Text: "acelasi", Limit: limit})
		must(t, err)
		if len(got) == 0 || len(got) > maxLimit {
			t.Fatalf("limit %d returned %d rows", limit, len(got))
		}
	}
	if _, err := s.Search(ctx, SearchQuery{Text: "   ", Limit: 10}); !errors.Is(err, ErrEmptyQuery) {
		t.Fatalf("empty query: %v", err)
	}
}

func TestListChatsLimitIsClamped(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", LastActivity: 1}))
	for _, limit := range []int{-1, 0, 1000} {
		got, err := s.ListChats(ctx, "all", "", ChatCursor{}, limit)
		must(t, err)
		if len(got) != 1 {
			t.Fatalf("limit %d returned %d chats", limit, len(got))
		}
	}
}

func TestSearchSinceUntil(t *testing.T) {
	s, ctx := open(t), context.Background()
	for i, ts := range []int64{10, 20, 30} {
		must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: fmt.Sprint(i), SenderID: "x", TS: ts, Text: "raport", Kind: "text"}}))
	}
	got, err := s.Search(ctx, SearchQuery{Text: "raport", Since: 15, Until: 25, Limit: 10})
	must(t, err)
	if len(got) != 1 || got[0].TS != 20 {
		t.Fatalf("window ignored: %+v", got)
	}
}

func TestSearchWithoutFTSIndex(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "1", SenderID: "x", TS: 10, Text: "Brașov în zori", Kind: "text"},
	}))
	s.fts = false // as in a binary built without FTS5
	for _, q := range []string{"brasov", "BRAȘOV", "în"} {
		got, err := s.Search(ctx, SearchQuery{Text: q, Limit: 10})
		must(t, err)
		if len(got) != 1 {
			t.Fatalf("%q without the index: %+v", q, got)
		}
	}
}

func TestSearchUsesTheSameUnicodeAndLiteralMatchingInBothModes(t *testing.T) {
	s, ctx := open(t), context.Background()
	const text = "Bras\u0326ov și câine, ΕΛΛΆΔΑ, 100%_, \"abc\", ☕️a"
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "a", ID: "1", TS: 10, Text: text, Kind: "text"}}))
	for _, useFTS := range []bool{s.UsesFTS(), false} {
		s.fts = useFTS
		for _, q := range []string{"asov", "Bras\u0326ov", "cainE și", "ελλαδα", "%_", "100%_", "\"abc\"", "☕️a"} {
			got, err := s.Search(ctx, SearchQuery{Text: q})
			must(t, err)
			if len(got) != 1 || got[0].Text != text {
				t.Fatalf("FTS=%t, query=%q: %+v", useFTS, q, got)
			}
		}
		got, err := s.Search(ctx, SearchQuery{Text: "100X_"})
		must(t, err)
		if len(got) != 0 {
			t.Fatalf("FTS=%t: literal search matched %v", useFTS, got)
		}
	}
}

func TestFindContactsRejectsEmptyName(t *testing.T) {
	s, ctx := open(t), context.Background()
	if _, err := s.FindContacts(ctx, "   ", 10); !errors.Is(err, ErrEmptyQuery) {
		t.Fatalf("empty name: %v", err)
	}
}

func TestFindContactsMergesContactAndGroup(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "g", "Transport"))
	must(t, s.UpsertChat(ctx, Chat{ID: "g", Kind: "group", Name: "Transport Zsofia"}))
	got, err := s.FindContacts(ctx, "transport", 10)
	must(t, err)
	if len(got) != 1 || got[0].ID != "g" || got[0].ChatID != "g" || got[0].Kind != "group" {
		t.Fatalf("one entity should produce one contact: %+v", got)
	}
}

func TestCounts(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", Encrypted: true}))
	must(t, s.UpsertChat(ctx, Chat{ID: "b", Kind: "group"}))
	must(t, s.UpsertContact(ctx, "u1", "Ana"))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "a", ID: "1", SenderID: "u1", TS: 1, Text: "x", Kind: "text"}}))
	got, err := s.Counts(ctx)
	must(t, err)
	if want := (Counts{Chats: 2, Encrypted: 1, Messages: 1, Contacts: 1, OldestTS: 1, NewestTS: 1, UnreadChats: 1, UnreadMessages: 1}); got != want {
		t.Fatalf("counts: %+v, want %+v", got, want)
	}
}

func TestOpenRejectsBadPaths(t *testing.T) {
	for _, path := range []string{"", filepath.Join(t.TempDir(), "a?b.db"), filepath.Join(t.TempDir(), "a#b.db")} {
		if s, err := Open(path); err == nil {
			s.Close()
			t.Fatalf("accepted path %q", path)
		}
	}
}

func TestOpenMigratesLegacyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`
		CREATE TABLE messages (
			chat_id   TEXT NOT NULL,
			id        TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			from_me   INTEGER NOT NULL,
			ts        INTEGER NOT NULL,
			text      TEXT NOT NULL DEFAULT '',
			kind      TEXT NOT NULL DEFAULT 'text',
			PRIMARY KEY (chat_id, id)
		);
		INSERT INTO messages VALUES ('c', 'm', 'u', 0, 10, 'Brașov', 'text');`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openAt(t, path)
	var version int
	if err = s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version %d, want %d", version, schemaVersion)
	}
	var folded string
	if err = s.db.QueryRow(`SELECT text_folded FROM messages WHERE id = 'm'`).Scan(&folded); err != nil {
		t.Fatal(err)
	}
	if folded != "brasov" {
		t.Fatalf("folded text: %q", folded)
	}
	got, err := s.Search(context.Background(), SearchQuery{Text: "brasov", Limit: 10})
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("migrated message not searchable: %+v", got)
	}

	// Reopening must not migrate again.
	must(t, s.Close())
	s = openAt(t, path)
	if got, err = s.Search(context.Background(), SearchQuery{Text: "brasov", Limit: 10}); err != nil || len(got) != 1 {
		t.Fatalf("after reopen: %+v, %v", got, err)
	}
}

func TestOpenMigratesDatabaseWithFTS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old-fts.db")
	s, ctx := openAt(t, path), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "1", SenderID: "u", TS: 10, Text: "Bras\u0326ov", Kind: "text"}}))
	if s.UsesFTS() {
		_, err := s.db.Exec(`
			DROP TRIGGER messages_ai;
			DROP TRIGGER messages_ad;
			DROP TRIGGER messages_au;
			DROP TABLE messages_fts;
			CREATE VIRTUAL TABLE messages_fts USING fts5(
				text, content='messages', content_rowid='rowid', tokenize='trigram remove_diacritics 1'
			);
			CREATE TRIGGER messages_au AFTER UPDATE OF text ON messages BEGIN
				INSERT INTO messages_fts(messages_fts, rowid, text) VALUES ('delete', old.rowid, old.text);
				INSERT INTO messages_fts(rowid, text) VALUES (new.rowid, new.text);
			END;
			INSERT INTO messages_fts(messages_fts) VALUES ('rebuild');`)
		must(t, err)
	}
	// Rewind to the previous schema: no folded column, no version. The FTS index
	// and its triggers stay, which is what makes this the real upgrade path.
	if _, err := s.db.Exec(`ALTER TABLE messages DROP COLUMN text_folded; PRAGMA user_version = 0;`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	migrated := openAt(t, path)
	var folded string
	if err := migrated.db.QueryRow(`SELECT text_folded FROM messages WHERE id = '1'`).Scan(&folded); err != nil {
		t.Fatal(err)
	}
	if folded != "brasov" {
		t.Fatalf("folded text after upgrade: %q", folded)
	}
	got, err := migrated.Search(ctx, SearchQuery{Text: "brasov", Limit: 10})
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("search after upgrade: %+v", got)
	}
	if migrated.UsesFTS() != s.UsesFTS() {
		t.Fatalf("index availability changed across the upgrade")
	}
	must(t, migrated.EditMessage(ctx, "c", "1", "Sibiu", 20))
	stale, err := migrated.Search(ctx, SearchQuery{Text: "brasov"})
	must(t, err)
	fresh, err := migrated.Search(ctx, SearchQuery{Text: "sibiu"})
	must(t, err)
	if len(stale) != 0 || len(fresh) != 1 {
		t.Fatalf("index triggers after upgrade: stale=%+v fresh=%+v", stale, fresh)
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	s := openAt(t, path)
	if _, err := s.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())
	if other, err := Open(path); err == nil {
		other.Close()
		t.Fatal("opened a database written by a newer schema version")
	}
}

func TestMessagesLimitIsClamped(t *testing.T) {
	s, ctx := open(t), context.Background()
	var msgs []Message
	for i := 0; i < 60; i++ {
		msgs = append(msgs, Message{ChatID: "c", ID: fmt.Sprint(i), SenderID: "x", TS: int64(i + 1), Text: "text", Kind: "text"})
	}
	must(t, s.UpsertMessages(ctx, msgs))
	got, err := s.Messages(ctx, MessageRange{ChatID: "c", Limit: -1})
	must(t, err)
	if len(got) != defaultLimit {
		t.Fatalf("limit -1 returned %d messages, want %d", len(got), defaultLimit)
	}
}

func TestSearchIndexIsRebuiltForExistingMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rebuild.db")
	s, ctx := openAt(t, path), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "1", SenderID: "u", TS: 10, Text: "Brașov", Kind: "text"}}))
	if !s.UsesFTS() {
		t.Skip("built without FTS5")
	}
	if _, err := s.db.Exec(`
		DROP TRIGGER IF EXISTS messages_ai;
		DROP TRIGGER IF EXISTS messages_ad;
		DROP TRIGGER IF EXISTS messages_au;
		DROP TABLE IF EXISTS messages_fts;`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	if !reopened.UsesFTS() {
		t.Fatal("the index was not recreated")
	}
	got, err := reopened.Search(ctx, SearchQuery{Text: "brasov", Limit: 10})
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("the index was not rebuilt: %+v", got)
	}
}

func ids(cs []Chat) string {
	out := ""
	for _, c := range cs {
		out += c.ID
	}
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestLiveJIDLinksAGroup(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{
		ID: "fb:live:group:1", Kind: "group", Name: "Family",
		LiveJID: "123@g.us", LastActivity: 100,
	}))
	got, err := s.ChatByLiveJID(ctx, "123@g.us")
	must(t, err)
	if got.ID != "fb:live:group:1" || got.Kind != "group" || got.Name != "Family" {
		t.Fatalf("live jid lookup: %+v", got)
	}
	if _, err = s.ChatByLiveJID(ctx, "missing@g.us"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing live jid: %v", err)
	}
	if err = s.SetLiveJID(ctx, "fb:live:group:1", "456@g.us"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ChatByLiveJID(ctx, "123@g.us"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old live jid still resolves: %v", err)
	}
	if got, err = s.ChatByLiveJID(ctx, "456@g.us"); err != nil || got.ID != "fb:live:group:1" {
		t.Fatalf("new live jid: %+v %v", got, err)
	}
	// An update that does not carry the JID must keep the existing link.
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:group:1", Kind: "group", Name: "Family"}))
	if got, err = s.ChatByLiveJID(ctx, "456@g.us"); err != nil || got.ID != "fb:live:group:1" {
		t.Fatalf("link lost on update: %+v %v", got, err)
	}
	if err = s.SetLiveJID(ctx, "missing", "x@g.us"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing chat: %v", err)
	}
}

func TestOpenMigratesV2ChatsToLiveJID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.db")
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`
		CREATE TABLE chats (
			id            TEXT PRIMARY KEY,
			fb_thread_key INTEGER NOT NULL DEFAULT 0,
			kind          TEXT NOT NULL,
			encrypted     INTEGER NOT NULL DEFAULT 0,
			name          TEXT NOT NULL DEFAULT '',
			last_activity INTEGER NOT NULL DEFAULT 0,
			last_read     INTEGER NOT NULL DEFAULT 0,
			snippet       TEXT NOT NULL DEFAULT ''
		);
		INSERT INTO chats (id, kind, name, last_activity, last_read)
			VALUES ('old', 'group', 'Old group', 10, 10);
		PRAGMA user_version = 2;`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openAt(t, path)
	ctx := context.Background()
	got, err := s.Chat(ctx, "old")
	must(t, err)
	if got.Name != "Old group" || got.LiveJID != "" || got.Kind != "group" {
		t.Fatalf("migrated chat: %+v", got)
	}
	var version int
	if err = s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version %d, want %d", version, schemaVersion)
	}
	if err = s.SetLiveJID(ctx, "old", "789@g.us"); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())
	reopened := openAt(t, path)
	got, err = reopened.ChatByLiveJID(ctx, "789@g.us")
	must(t, err)
	if got.ID != "old" {
		t.Fatalf("live jid after reopen: %+v", got)
	}
}

func TestOpenUsesWAL(t *testing.T) {
	s := open(t)
	var mode string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode %q", mode)
	}
	var timeout int
	if err := s.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout < 5000 {
		t.Fatalf("busy_timeout %d", timeout)
	}
	var synchronous int
	if err := s.db.QueryRow(`PRAGMA synchronous`).Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if synchronous < 2 {
		t.Fatalf("synchronous %d, want FULL (2) or EXTRA", synchronous)
	}
}

func TestUpsertMessageRepairsZeroTimestamp(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "a", TS: 0, Text: "zero", Kind: "text"}}))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "a", TS: 100, Text: "zero", Kind: "text"}}))
	got, err := s.Message(ctx, "c", "m")
	must(t, err)
	if got.TS != 100 {
		t.Fatalf("timestamp stayed at zero: %+v", got)
	}
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "a", TS: 50, Text: "later text", Kind: "text"}}))
	got, err = s.Message(ctx, "c", "m")
	must(t, err)
	if got.TS != 100 || got.Text != "later text" {
		t.Fatalf("a real timestamp was moved backwards: %+v", got)
	}
}

func TestDuplicateLiveLinkIsRejected(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", FBThreadKey: 7, Name: "Ana"}))
	err := s.UpsertChat(ctx, Chat{ID: "b", Kind: "individual", FBThreadKey: 7, Name: "Ana"})
	var conflict *LinkConflictError
	if !errors.As(err, &conflict) || conflict.OwnerID != "a" {
		t.Fatalf("thread key conflict: %v", err)
	}
	if _, err = s.Chat(ctx, "b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("conflicting chat was created: %v", err)
	}
	must(t, s.UpsertChat(ctx, Chat{ID: "g", Kind: "group", LiveJID: "1@g.us", Name: "Family"}))
	err = s.SetLiveJID(ctx, "a", "1@g.us")
	if !errors.As(err, &conflict) || conflict.OwnerID != "g" {
		t.Fatalf("jid conflict: %v", err)
	}
}

func TestMigrationClearsDuplicateLiveLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dup.db")
	s := openAt(t, path)
	ctx := context.Background()
	if _, err := s.db.Exec(`
		DROP INDEX IF EXISTS chats_fb_thread_key_unique;
		DROP INDEX IF EXISTS chats_live_jid_unique;
		PRAGMA user_version = 14`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`
		INSERT INTO chats (id, fb_thread_key, live_jid, kind, encrypted, name, last_activity, last_read, snippet)
		VALUES ('fb:live:keep', 7, '9@g.us', 'individual', 0, 'Keep', 0, 0, ''),
		       ('fb:live:drop', 7, '9@g.us', 'individual', 1, 'Drop', 0, 0, '')`); err != nil {
		t.Fatal(err)
	}
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "fb:live:keep", ID: "m", SenderID: "a", TS: 10, Text: "stay", Kind: "text"}}))
	must(t, s.Close())

	reopened := openAt(t, path)
	keep, err := reopened.Chat(ctx, "fb:live:keep")
	must(t, err)
	drop, err := reopened.Chat(ctx, "fb:live:drop")
	must(t, err)
	if keep.FBThreadKey != 7 || keep.LiveJID != "9@g.us" {
		t.Fatalf("keeper lost its link: %+v", keep)
	}
	if drop.FBThreadKey != 0 || drop.LiveJID != "" {
		t.Fatalf("duplicate link survived: %+v", drop)
	}
	msgs, err := reopened.Messages(ctx, MessageRange{ChatID: "fb:live:drop", Limit: 10})
	must(t, err)
	if len(msgs) != 0 {
		t.Fatalf("dedupe moved messages: %+v", msgs)
	}
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version %d", version)
	}
}

func TestFTSSearchSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fts.db")
	s := openAt(t, path)
	if !s.UsesFTS() {
		t.Skip("FTS5 is not compiled in")
	}
	ctx := context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "a", TS: 10, Text: "cuvant unic", Kind: "text"}}))
	must(t, s.Close())

	reopened := openAt(t, path)
	found, err := reopened.Search(ctx, SearchQuery{Text: "cuvant", Limit: 10})
	must(t, err)
	if len(found) != 1 || found[0].ID != "m" {
		t.Fatalf("search after reopen: %+v", found)
	}
}

func TestFTSRebuildsWhenIndexIsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fts.db")
	s := openAt(t, path)
	if !s.UsesFTS() {
		t.Skip("FTS5 is not compiled in")
	}
	ctx := context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "a", TS: 10, Text: "cuvant unic", Kind: "text"}}))
	var rowid int64
	var text string
	if err := s.db.QueryRow(`SELECT rowid, text_folded FROM messages WHERE id = 'm'`).Scan(&rowid, &text); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO messages_fts(messages_fts, rowid, text_folded) VALUES ('delete', ?, ?)`, rowid, text); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	found, err := reopened.Search(ctx, SearchQuery{Text: "cuvant", Limit: 10})
	must(t, err)
	if len(found) != 1 || found[0].ID != "m" {
		t.Fatalf("search after rebuild: %+v", found)
	}
}
