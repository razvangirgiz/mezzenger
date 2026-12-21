package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestQueryChatsSQLPaginationParity(t *testing.T) {
	s, ctx := open(t), context.Background()
	for i, id := range []string{"z", "a", "b", "é", "c", "empty"} {
		kind := "individual"
		if i%2 == 0 {
			kind = "group"
		}
		must(t, s.UpsertChat(ctx, Chat{ID: id, Kind: kind, Name: id, LastActivity: int64(100 - i*10), LastRead: 50}))
		if id != "empty" {
			must(t, s.UpsertMessages(ctx, []Message{
				{ChatID: id, ID: "old", TS: 40, Kind: "text", Text: "read"},
				{ChatID: id, ID: "new", TS: 200, Kind: "text", Text: id, FromMe: i%2 == 0},
				{ChatID: id, ID: "event", TS: 201, Kind: "system"},
			}))
		}
	}
	rows, err := s.db.QueryContext(ctx, chatSelect)
	must(t, err)
	all, err := scanChats(rows)
	must(t, err)
	sortChats(all)
	for _, filter := range []string{"all", "unread", "groups", "individual"} {
		t.Run(filter, func(t *testing.T) {
			want := make([]Chat, 0)
			for _, c := range all {
				if filter == "unread" && !c.Unread() || filter == "groups" && c.Kind != "group" || filter == "individual" && c.Kind != "individual" {
					continue
				}
				want = append(want, c)
			}
			got := make([]Chat, 0)
			cursor := ChatCursor{}
			for pages := 0; ; pages++ {
				if pages > len(all) {
					t.Fatal("pagination did not terminate")
				}
				page, err := s.ListChats(ctx, filter, "", cursor, 2)
				must(t, err)
				if len(page) == 0 {
					if page == nil {
						t.Fatal("empty page must be non-nil")
					}
					break
				}
				got = append(got, page...)
				last := page[len(page)-1]
				cursor = ChatCursor{LastActivity: last.LastActivity, ID: last.ID}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ListChats(cancelled, "all", "", ChatCursor{}, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled query: %v", err)
	}
}

func TestListChatsPagesTiedActivity(t *testing.T) {
	s, ctx := open(t), context.Background()
	for _, id := range []string{"a", "b", "c"} {
		must(t, s.UpsertChat(ctx, Chat{ID: id, Kind: "individual", LastActivity: 100}))
	}
	var got []string
	cursor := ChatCursor{}
	for {
		page, err := s.ListChats(ctx, "all", "", cursor, 1)
		must(t, err)
		if len(page) == 0 {
			break
		}
		got = append(got, ids(page))
		cursor = ChatCursor{LastActivity: page[0].LastActivity, ID: page[0].ID}
	}
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("chats with identical activity were skipped or repeated: %v", got)
	}
}

func TestMessagesPagesTiedTimestamps(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "a", SenderID: "x", TS: 10, Text: "a", Kind: "text"},
		{ChatID: "c", ID: "b", SenderID: "x", TS: 10, Text: "b", Kind: "text"},
		{ChatID: "c", ID: "c", SenderID: "x", TS: 10, Text: "c", Kind: "text"},
		{ChatID: "c", ID: "d", SenderID: "x", TS: 20, Text: "d", Kind: "text"},
	}))
	first, err := s.Messages(ctx, MessageRange{ChatID: "c", Limit: 2})
	must(t, err)
	if len(first) != 2 || first[0].ID != "c" || first[1].ID != "d" {
		t.Fatalf("newest page: %+v", first)
	}
	older, err := s.Messages(ctx, MessageRange{
		ChatID: "c",
		Before: MessageCursor{TS: first[0].TS, ID: first[0].ID},
		Limit:  2,
	})
	must(t, err)
	if len(older) != 2 || older[0].ID != "a" || older[1].ID != "b" {
		t.Fatalf("older page: %+v", older)
	}
	rest, err := s.Messages(ctx, MessageRange{
		ChatID: "c",
		Before: MessageCursor{TS: older[0].TS, ID: older[0].ID},
		Limit:  2,
	})
	must(t, err)
	if len(rest) != 0 {
		t.Fatalf("messages repeated: %+v", rest)
	}
}

func TestMessagesSince(t *testing.T) {
	s, ctx := open(t), context.Background()
	for i, ts := range []int64{10, 20, 30} {
		must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: string(rune('a' + i)), SenderID: "x", TS: ts, Text: "text", Kind: "text"}}))
	}
	all, err := s.Messages(ctx, MessageRange{ChatID: "c", Since: 15, Limit: 10})
	must(t, err)
	if len(all) != 2 || all[0].TS != 20 || all[1].TS != 30 {
		t.Fatalf("since: %+v", all)
	}
	newest, err := s.Messages(ctx, MessageRange{ChatID: "c", Since: 15, Limit: 1})
	must(t, err)
	if len(newest) != 1 || newest[0].TS != 30 {
		t.Fatalf("newest within the window: %+v", newest)
	}
}

func TestUnreadChats(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", LastActivity: 30, LastRead: 5}))
	must(t, s.UpsertChat(ctx, Chat{ID: "b", Kind: "individual", LastActivity: 10, LastRead: 100}))
	must(t, s.UpsertChat(ctx, Chat{ID: "c", Kind: "individual", LastActivity: 50, LastRead: 0}))
	must(t, s.UpsertChat(ctx, Chat{ID: "d", Kind: "group", Name: "Grup", LastActivity: 40, LastRead: 0}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "1", SenderID: "ana", TS: 10, Text: "salut", Kind: "text"},
		{ChatID: "a", ID: "2", SenderID: "ana", TS: 20, Text: "iar", Kind: "text"},
		{ChatID: "a", ID: "3", SenderID: "me", TS: 30, FromMe: true, Text: "raspuns", Kind: "text"},
		{ChatID: "b", ID: "1", SenderID: "ana", TS: 10, Text: "citit", Kind: "text"},
		{ChatID: "c", ID: "1", SenderID: "me", TS: 50, FromMe: true, Text: "eu", Kind: "text"},
		{ChatID: "d", ID: "1", SenderID: "mihai", TS: 40, Text: "plecam", Kind: "text"},
	}))

	got, err := s.UnreadChats(ctx, 10)
	must(t, err)
	if len(got) != 2 || got[0].ID != "d" || got[1].ID != "a" {
		t.Fatalf("unread chats: %+v", got)
	}
	if got[0].UnreadMessages != 1 || got[0].Latest == nil || got[0].Latest.Text != "plecam" {
		t.Fatalf("group chat: %+v", got[0])
	}
	if got[1].UnreadMessages != 2 {
		t.Fatalf("unread count: %+v", got[1])
	}
	if got[1].Latest == nil || !got[1].Latest.FromMe {
		t.Fatalf("latest message should be mine: %+v", got[1].Latest)
	}

	n, err := s.UnreadCount(ctx, "a")
	must(t, err)
	if n != 2 {
		t.Fatalf("UnreadCount: %d", n)
	}
	if n, err = s.UnreadCount(ctx, "c"); err != nil || n != 0 {
		t.Fatalf("own messages counted as unread: %d, %v", n, err)
	}
}

func TestMessageByID(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: "m", SenderID: "x", TS: 10, Text: "text", Kind: "text"}}))
	m, err := s.Message(ctx, "c", "m")
	must(t, err)
	if m.Text != "text" || m.TS != 10 {
		t.Fatalf("message: %+v", m)
	}
	if m, err = s.Message(ctx, "c", "missing"); m != nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing message: %+v, %v", m, err)
	}
}

func TestChatsByID(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "42", Kind: "individual", LastActivity: 100}))
	must(t, s.UpsertContact(ctx, "42", "Zsófia"))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "42", ID: "1", SenderID: "42", TS: 150, Text: "salut", Kind: "text"}}))
	got, err := s.ChatsByID(ctx, []string{"42", "42", "", "missing"})
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("chats: %+v", got)
	}
	if c := got["42"]; c.Name != "Zsófia" || c.LastActivity != 150 {
		t.Fatalf("resolved chat: %+v", c)
	}
}

func TestContactNames(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "1", "Ana"))
	must(t, s.UpsertContact(ctx, "2", "Zsófia"))
	got, err := s.ContactNames(ctx, []string{"1", "2", "1", "", "missing"})
	must(t, err)
	if len(got) != 2 || got["1"] != "Ana" || got["2"] != "Zsófia" {
		t.Fatalf("names: %+v", got)
	}
}

func TestLatestTS(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "a", SenderID: "x", TS: 10, Text: "a", Kind: "text"},
		{ChatID: "c", ID: "b", SenderID: "x", TS: 30, Text: "b", Kind: "text"},
	}))
	ts, err := s.LatestTS(ctx, "c")
	must(t, err)
	if ts != 30 {
		t.Fatalf("latest: %d", ts)
	}
	if ts, err = s.LatestTS(ctx, "empty"); err != nil || ts != 0 {
		t.Fatalf("empty chat: %d, %v", ts, err)
	}
}

func TestCountsOnEmptyArchive(t *testing.T) {
	s, ctx := open(t), context.Background()
	got, err := s.Counts(ctx)
	must(t, err)
	if got != (Counts{}) {
		t.Fatalf("empty archive counts: %+v", got)
	}
}

func TestMessagesSinceIsInclusive(t *testing.T) {
	s, ctx := open(t), context.Background()
	for i, ts := range []int64{10, 20, 30} {
		must(t, s.UpsertMessages(ctx, []Message{{ChatID: "c", ID: string(rune('a' + i)), SenderID: "x", TS: ts, Text: "text", Kind: "text"}}))
	}
	got, err := s.Messages(ctx, MessageRange{ChatID: "c", Since: 20, Limit: 10})
	must(t, err)
	if len(got) != 2 || got[0].TS != 20 {
		t.Fatalf("since is not inclusive: %+v", got)
	}
}

func TestSearchBySender(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "1", SenderID: "ana", TS: 10, Text: "salut acolo", Kind: "text"},
		{ChatID: "b", ID: "2", SenderID: "mihai", TS: 20, Text: "salut si tie", Kind: "text"},
	}))
	got, err := s.Search(ctx, SearchQuery{Text: "salut", SenderID: "ana", Limit: 10})
	must(t, err)
	if len(got) != 1 || got[0].SenderID != "ana" {
		t.Fatalf("sender filter: %+v", got)
	}
}

func TestParticipantsLinkContactToChat(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "p:ana", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "p:me", "Sam Rivers"))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:inbox/ana_1", Kind: "individual", Name: "Ana Pop", LastActivity: 100}))
	must(t, s.UpsertParticipants(ctx, "fb:inbox/ana_1", []Contact{
		{ID: "p:ana", Name: "Ana Pop"},
		{ID: "p:me", Name: "Sam Rivers"},
	}))

	parts, err := s.ChatParticipants(ctx, "fb:inbox/ana_1")
	must(t, err)
	if len(parts) != 2 || parts[0].Name != "Ana Pop" || parts[1].Name != "Sam Rivers" {
		t.Fatalf("participants: %+v", parts)
	}

	got, err := s.FindContacts(ctx, "ana", 10)
	must(t, err)
	if len(got) != 1 || got[0].ID != "p:ana" || got[0].ChatID != "fb:inbox/ana_1" {
		t.Fatalf("contact should resolve to the chat through participants: %+v", got)
	}

	// A re-import with a shorter participant list drops the old link.
	must(t, s.UpsertParticipants(ctx, "fb:inbox/ana_1", []Contact{{ID: "p:me", Name: "Sam Rivers"}}))
	parts, err = s.ChatParticipants(ctx, "fb:inbox/ana_1")
	must(t, err)
	if len(parts) != 1 || parts[0].ID != "p:me" {
		t.Fatalf("participants were not replaced: %+v", parts)
	}
	got, err = s.FindContacts(ctx, "ana", 10)
	must(t, err)
	if len(got) != 1 || got[0].ChatID != "" {
		t.Fatalf("stale link survived: %+v", got)
	}
}

func TestSearchPagesWithCursor(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "a", SenderID: "x", TS: 10, Text: "raport unu", Kind: "text"},
		{ChatID: "c", ID: "b", SenderID: "x", TS: 10, Text: "raport doi", Kind: "text"},
		{ChatID: "c", ID: "c", SenderID: "x", TS: 20, Text: "raport trei", Kind: "text"},
	}))
	first, err := s.Search(ctx, SearchQuery{Text: "raport", Limit: 2})
	must(t, err)
	if len(first) != 2 || first[0].ID != "c" || first[1].ID != "b" {
		t.Fatalf("first page: %+v", first)
	}
	next, err := s.Search(ctx, SearchQuery{
		Text:   "raport",
		Before: SearchCursor{MessageCursor: MessageCursor{TS: first[1].TS, ID: first[1].ID}},
		Limit:  2,
	})
	must(t, err)
	if len(next) != 1 || next[0].ID != "a" {
		t.Fatalf("second page: %+v", next)
	}
}

func TestSchemaVersionAndIntegrity(t *testing.T) {
	s, ctx := open(t), context.Background()
	version, err := s.SchemaVersion(ctx)
	must(t, err)
	if version != schemaVersion {
		t.Fatalf("schema version %d, want %d", version, schemaVersion)
	}
	check, err := s.IntegrityCheck(ctx)
	must(t, err)
	if check != "ok" {
		t.Fatalf("integrity: %q", check)
	}
}

func TestOpenTightensPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file permissions")
	}
	path := filepath.Join(t.TempDir(), "private.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	s := openAt(t, path)
	if err := s.UpsertChat(context.Background(), Chat{ID: "a", Kind: "individual"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("%s has mode %o, want 600", name, mode)
		}
	}
}

func TestThreadKeyLookup(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:inbox/ana", Kind: "individual", Name: "Ana Pop", LastActivity: 100}))
	must(t, s.SetThreadKey(ctx, "fb:inbox/ana", 222))
	got, err := s.ChatByThreadKey(ctx, 222)
	must(t, err)
	if got.ID != "fb:inbox/ana" {
		t.Fatalf("thread key lookup: %+v", got)
	}
	if _, err = s.ChatByThreadKey(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing key: %v", err)
	}
	if err = s.SetThreadKey(ctx, "missing", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing chat: %v", err)
	}

	if err = s.TouchChat(ctx, "fb:inbox/ana", 300); err != nil {
		t.Fatal(err)
	}
	got, err = s.Chat(ctx, "fb:inbox/ana")
	must(t, err)
	if got.LastActivity != 300 || got.UnreadMessages != 0 {
		t.Fatalf("touch: %+v", got)
	}
}

func TestThreadKeyCanBeReplaced(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", Name: "A", LastActivity: 10, FBThreadKey: 1}))
	if err := s.SetThreadKey(ctx, "a", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChatByThreadKey(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old key still resolves: %v", err)
	}
	got, err := s.ChatByThreadKey(ctx, 2)
	must(t, err)
	if got.ID != "a" {
		t.Fatalf("new key: %+v", got)
	}
}

func TestRelinkingTheSameKeySucceeds(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "a", Kind: "individual", Name: "A", FBThreadKey: 7}))
	if err := s.SetThreadKey(ctx, "a", 7); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLiveJID(ctx, "a", "1@g.us"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLiveJID(ctx, "a", "1@g.us"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Chat(ctx, "a")
	must(t, err)
	if got.FBThreadKey != 7 || got.LiveJID != "1@g.us" {
		t.Fatalf("link was cleared: %+v", got)
	}
}

func TestNoteThreadActivity(t *testing.T) {
	type step struct {
		ts      int64
		snippet string
		read    int64
	}
	cases := []struct {
		name              string
		steps             []step
		wantAct, wantRead int64
		wantSnippet       string
	}{
		{"first row", []step{{5000, "hi", 3000}}, 5000, 3000, "hi"},
		{"older row changes nothing", []step{{5000, "new", 3000}, {4000, "old", 1000}}, 5000, 3000, "new"},
		{"newer row replaces snippet", []step{{5000, "a", 0}, {6000, "b", 6000}}, 6000, 6000, "b"},
		{"blank snippet keeps the stored one", []step{{5000, "a", 0}, {6000, " ", 0}}, 6000, 0, "a"},
		{"no activity keeps the snippet", []step{{0, "x", 0}}, 0, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx := open(t), context.Background()
			must(t, s.UpsertChat(ctx, Chat{ID: "g", Kind: "group", Name: "Trip"}))
			for _, st := range tc.steps {
				must(t, s.NoteThreadActivity(ctx, "g", st.ts, st.snippet, st.read))
			}
			c, err := s.Chat(ctx, "g")
			must(t, err)
			if c.LastActivity != tc.wantAct || c.LastRead != tc.wantRead || c.Snippet != tc.wantSnippet {
				t.Fatalf("chat = %+v", c)
			}
		})
	}
	s := open(t)
	if err := s.NoteThreadActivity(context.Background(), "missing", 1, "", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing chat: %v", err)
	}
}
