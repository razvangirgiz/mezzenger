package fbexport

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

const testExport = "testdata/export"

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestImport(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	stats, err := Import(ctx, st, Options{Root: testExport, Me: "Sam Rivers"})
	if err != nil {
		t.Fatal(err)
	}
	want := Stats{Threads: 3, Chats: 3, Messages: 11, FromMe: 2, Contacts: 4, Participants: 7, Skipped: 1}
	if stats != want {
		t.Fatalf("stats %+v, want %+v", stats, want)
	}

	ana, err := st.Chat(ctx, "fb:inbox/ana_123")
	if err != nil {
		t.Fatal(err)
	}
	if ana.Name != "Ana Pop" || ana.Kind != "individual" || ana.UnreadMessages != 0 {
		t.Fatalf("ana chat: %+v", ana)
	}
	if ana.LastActivity != 1690000030000 || ana.LastRead != 1690000030000 {
		t.Fatalf("imported history should be read: %+v", ana)
	}
	group, err := st.Chat(ctx, "fb:archived_threads/transport_9")
	if err != nil {
		t.Fatal(err)
	}
	if group.Name != "Transport" || group.Kind != "group" {
		t.Fatalf("group chat: %+v", group)
	}
	old, err := st.Chat(ctx, "fb:inbox/old_5")
	if err != nil {
		t.Fatalf("single message.json thread: %v", err)
	}
	if old.Name != "Ioana Marin" || old.Kind != "individual" {
		t.Fatalf("old-style thread: %+v", old)
	}

	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:inbox/ana_123", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 8 {
		t.Fatalf("messages: %d", len(msgs))
	}
	byText := map[string]store.Message{}
	kinds := map[string]int{}
	for _, m := range msgs {
		byText[m.Text] = m
		kinds[m.Kind]++
	}
	if m, ok := byText["Bună, ai trimis factura?"]; !ok || m.FromMe || m.SenderID != "p:ana-pop" || m.TS != 1690000000000 {
		t.Fatalf("mojibake or sender not repaired: %+v", m)
	}
	if m, ok := byText["Mulțumesc!"]; !ok || m.FromMe {
		t.Fatalf("diacritics message: %+v", m)
	}
	if m, ok := byText["Da, acum trimit."]; !ok || !m.FromMe || m.SenderID != "p:sam-rivers" {
		t.Fatalf("own message: %+v", m)
	}
	if m, ok := byText["https://example.com/factura"]; !ok || m.Kind != "link" {
		t.Fatalf("share message: %+v", m)
	}
	if kinds["photo"] != 1 || kinds["unsent"] != 1 || kinds["link"] != 1 || kinds["text"] != 5 {
		t.Fatalf("kinds: %+v", kinds)
	}

	ids := map[string]bool{}
	for _, m := range msgs {
		if m.TS != 1690000000000 {
			continue
		}
		if !strings.HasPrefix(m.ID, "1690000000000-ana-pop") {
			t.Fatalf("id: %q", m.ID)
		}
		ids[m.ID] = true
	}
	if len(ids) != 3 {
		t.Fatalf("three messages share a timestamp but got %d ids: %v", len(ids), ids)
	}

	parts, err := st.ChatParticipants(ctx, "fb:archived_threads/transport_9")
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 || parts[0].Name != "Ana Pop" || parts[1].Name != "Mihai Ionescu" || parts[2].Name != "Sam Rivers" {
		t.Fatalf("participants: %+v", parts)
	}
	found, err := st.FindContacts(ctx, "ana pop", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ChatID != "fb:inbox/ana_123" {
		t.Fatalf("contact should point at the 1:1 chat: %+v", found)
	}

	groupMsgs, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:archived_threads/transport_9", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(groupMsgs) != 2 || groupMsgs[1].Text != "Plecăm la 8." || groupMsgs[1].SenderID != "p:mihai-ionescu" {
		t.Fatalf("group messages: %+v", groupMsgs)
	}

	counts, err := st.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts.Chats != 3 || counts.Messages != 11 || counts.Contacts != 4 {
		t.Fatalf("counts: %+v", counts)
	}
	if counts.UnreadChats != 0 || counts.UnreadMessages != 0 {
		t.Fatalf("imported history should not be unread: %+v", counts)
	}
}

func TestImportIsIdempotent(t *testing.T) {
	st := openStore(t)
	opts := Options{Root: testExport, Me: "Sam Rivers"}
	first, err := Import(context.Background(), st, opts)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Import(context.Background(), st, opts)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("second import differs:\n%+v\n%+v", first, second)
	}
	counts, err := st.Counts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if counts.Chats != 3 || counts.Messages != 11 || counts.Contacts != 4 {
		t.Fatalf("duplicated data: %+v", counts)
	}
}

func TestImportUpdatesEditedMessage(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "export")
	copyTree(t, testExport, dst)
	st := openStore(t)
	ctx := context.Background()
	opts := Options{Root: dst, Me: "Sam Rivers"}
	if _, err := Import(ctx, st, opts); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(dst, "your_activity_across_facebook", "messages", "inbox", "ana_123", "message_1.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("Da, acum trimit."), []byte("Da, trimit acum."))
	if err = os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err = Import(ctx, st, opts); err != nil {
		t.Fatal(err)
	}

	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:inbox/ana_123", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 8 {
		t.Fatalf("an edit created a duplicate: %d messages", len(msgs))
	}
	found := false
	for _, m := range msgs {
		if m.Text == "Da, trimit acum." && m.FromMe {
			found = true
		}
		if m.Text == "Da, acum trimit." {
			t.Fatalf("old text survived: %+v", m)
		}
	}
	if !found {
		t.Fatal("edited text was not imported")
	}
}

func TestImportUnsendClearsStoredTextAndStaysUnsentOnReplay(t *testing.T) {
	for _, tc := range []struct {
		name, file, original, unsent string
	}{
		{"official", "messages/inbox/ana/message_1.json",
			`{"participants":[{"name":"Owner"},{"name":"Ana"}],"messages":[{"sender_name":"Owner","timestamp_ms":1000,"content":"confidential"}]}`,
			`{"participants":[{"name":"Owner"},{"name":"Ana"}],"messages":[{"sender_name":"Owner","timestamp_ms":1000,"is_unsent":true,"share":{"link":"https://example.com/confidential"}}]}`},
		{"flat", "Ana_1.json",
			`{"participants":["Owner","Ana"],"threadName":"Ana","messages":[{"senderName":"Owner","timestamp":1000,"text":"confidential"}]}`,
			`{"participants":["Owner","Ana"],"threadName":"Ana","messages":[{"senderName":"Owner","timestamp":1000,"type":"placeholder"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, tc.file)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			st, ctx := openStore(t), context.Background()
			importJSON := func(payload string) {
				t.Helper()
				if err := os.WriteFile(file, []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := Import(ctx, st, Options{Root: root, Me: "Owner"}); err != nil {
					t.Fatal(err)
				}
			}
			importJSON(tc.original)
			matches, err := st.Search(ctx, store.SearchQuery{Text: "confidential"})
			if err != nil || len(matches) != 1 {
				t.Fatalf("first import: %+v, %v", matches, err)
			}
			message := matches[0]
			for _, payload := range []string{tc.unsent, tc.original} {
				importJSON(payload)
				got, err := st.Message(ctx, message.ChatID, message.ID)
				if err != nil || got.Kind != "unsent" || got.Text != "" {
					t.Fatalf("unsent message: %+v, %v", got, err)
				}
				matches, err = st.Search(ctx, store.SearchQuery{Text: "confidential"})
				if err != nil || len(matches) != 0 {
					t.Fatalf("unsent text remains searchable: %+v, %v", matches, err)
				}
			}
		})
	}
}

func TestImportWrongOwner(t *testing.T) {
	st := openStore(t)
	_, err := Import(context.Background(), st, Options{Root: testExport, Me: "Nobody"})
	if err == nil || !strings.Contains(err.Error(), "no participant named") {
		t.Fatalf("wrong owner: %v", err)
	}
	counts, err := st.Counts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if counts.Chats != 0 || counts.Messages != 0 {
		t.Fatalf("the import wrote data before validating the name: %+v", counts)
	}
}

func TestImportRequiresOwner(t *testing.T) {
	st := openStore(t)
	_, err := Import(context.Background(), st, Options{Root: testExport})
	if err == nil || !strings.Contains(err.Error(), "owner's name") {
		t.Fatalf("missing owner: %v", err)
	}
}

func TestDetectMe(t *testing.T) {
	name, counts, threads, err := DetectMe(testExport)
	if err != nil {
		t.Fatal(err)
	}
	if name != "Sam Rivers" || threads != 3 {
		t.Fatalf("detected %q in %d threads", name, threads)
	}
	if counts["Sam Rivers"] != 3 || counts["Ana Pop"] != 2 || counts["Mihai Ionescu"] != 1 {
		t.Fatalf("counts: %+v", counts)
	}
}

func TestFindMessagesDir(t *testing.T) {
	want := filepath.Join(testExport, "your_activity_across_facebook", "messages")
	for _, root := range []string{testExport, want} {
		got, err := findMessagesDir(root)
		if err != nil {
			t.Fatalf("%s: %v", root, err)
		}
		if got != want {
			t.Fatalf("%s: %q, want %q", root, got, want)
		}
	}
	if _, err := findMessagesDir(t.TempDir()); err == nil {
		t.Fatal("accepted a directory without an export")
	}
}

func TestFixEncoding(t *testing.T) {
	cases := map[string]string{
		"Bun\u00c4\u0083":   "Bună",
		"Plec\u00c4\u0083m": "Plecăm",
		"ChÃ¢teau":          "Château",
		"Brașov":            "Brașov",
		"café":              "café",
		"hello":             "hello",
		"":                  "",
	}
	for in, want := range cases {
		if got := fixEncoding(in); got != want {
			t.Fatalf("fixEncoding(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSlug(t *testing.T) {
	cases := map[string]string{
		"Ana Pop":  "ana-pop",
		"Ștefan":   "stefan",
		"  ":       "unknown",
		"!!!":      "unknown",
		"张伟":       "张伟",
		"Ana-Pop!": "ana-pop",
	}
	for in, want := range cases {
		if got := slug(in); got != want {
			t.Fatalf("slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

const testFlat = "testdata/flat"

func TestImportFlat(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	stats, err := Import(ctx, st, Options{Root: testFlat, Me: "Sam Rivers"})
	if err != nil {
		t.Fatal(err)
	}
	want := Stats{Threads: 3, Chats: 2, Messages: 8, FromMe: 2, Contacts: 3, Participants: 4}
	if stats != want {
		t.Fatalf("stats %+v, want %+v", stats, want)
	}

	ana, err := st.Chat(ctx, "fb:archive:1")
	if err != nil {
		t.Fatal(err)
	}
	if ana.Name != "Ana Pop" || ana.Kind != "individual" || ana.UnreadMessages != 0 {
		t.Fatalf("ana chat: %+v", ana)
	}
	if ana.LastActivity != 1690000040000 || ana.LastRead != 1690000040000 {
		t.Fatalf("imported history should be read: %+v", ana)
	}
	ion, err := st.Chat(ctx, "fb:archive:2")
	if err != nil {
		t.Fatal(err)
	}
	if ion.Name != "Ion Marin" || ion.Kind != "individual" {
		t.Fatalf("ion chat: %+v", ion)
	}
	if _, err := st.Chat(ctx, "fb:archive:3"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an empty thread created a chat: %v", err)
	}

	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:archive:1", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 7 {
		t.Fatalf("messages: %d", len(msgs))
	}
	byText := map[string]store.Message{}
	kinds := map[string]int{}
	for _, m := range msgs {
		byText[m.Text] = m
		kinds[m.Kind]++
	}
	if m := byText["Bună, ai trimis factura?"]; m.FromMe || m.SenderID != "p:ana-pop" {
		t.Fatalf("received message: %+v", m)
	}
	if m := byText["Da, acum trimit."]; !m.FromMe || m.SenderID != "p:sam-rivers" {
		t.Fatalf("own message: %+v", m)
	}
	if m := byText["https://example.com/factura"]; m.Kind != "link" {
		t.Fatalf("link message: %+v", m)
	}
	if kinds["text"] != 4 || kinds["media"] != 1 || kinds["unsent"] != 1 || kinds["link"] != 1 {
		t.Fatalf("kinds: %+v", kinds)
	}
	reactions, err := st.ReactionsForMessages(ctx, "fb:archive:1", []string{byText["Da, acum trimit."].ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(reactions[byText["Da, acum trimit."].ID]) != 1 {
		t.Fatalf("reactions: %+v", reactions)
	}
	reaction := reactions[byText["Da, acum trimit."].ID][0]
	if reaction.Emoji != "😍" || reaction.SenderID != "p:sam-rivers" {
		t.Fatalf("reaction: %+v", reaction)
	}
	ids := map[string]bool{}
	for _, m := range msgs {
		if m.TS == 1690000040000 {
			ids[m.ID] = true
		}
	}
	if len(ids) != 3 {
		t.Fatalf("three messages share a timestamp but got %d ids: %v", len(ids), ids)
	}

	found, err := st.FindContacts(ctx, "ana pop", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ChatID != "fb:archive:1" {
		t.Fatalf("contact should point at the chat: %+v", found)
	}

	counts, err := st.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts.Chats != 2 || counts.Messages != 8 || counts.Contacts != 3 {
		t.Fatalf("counts: %+v", counts)
	}
	if counts.UnreadMessages != 0 || counts.UnreadChats != 0 {
		t.Fatalf("imported history should not be unread: %+v", counts)
	}

	second, err := Import(ctx, st, Options{Root: testFlat, Me: "Sam Rivers"})
	if err != nil {
		t.Fatal(err)
	}
	if second != stats {
		t.Fatalf("re-import differs:\n%+v\n%+v", second, stats)
	}
	counts, err = st.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts.Chats != 2 || counts.Messages != 8 || counts.Contacts != 3 {
		t.Fatalf("re-import duplicated data: %+v", counts)
	}
}

func TestDetectMeFlat(t *testing.T) {
	name, counts, threads, err := DetectMe(testFlat)
	if err != nil {
		t.Fatal(err)
	}
	if name != "Sam Rivers" || threads != 3 {
		t.Fatalf("detected %q in %d threads", name, threads)
	}
	if counts["Sam Rivers"] != 3 || counts["Ana Pop"] != 1 {
		t.Fatalf("counts: %+v", counts)
	}
}

func TestImportFlatWrongOwner(t *testing.T) {
	st := openStore(t)
	_, err := Import(context.Background(), st, Options{Root: testFlat, Me: "Nobody"})
	if err == nil || !strings.Contains(err.Error(), "no participant named") {
		t.Fatalf("wrong owner: %v", err)
	}
	counts, err := st.Counts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if counts.Chats != 0 || counts.Messages != 0 {
		t.Fatalf("the import wrote data before validating the name: %+v", counts)
	}
}

func TestImportFlatGroup(t *testing.T) {
	dir := t.TempDir()
	payload := `{
		"participants": ["Me", "Ana Pop", "Ion Marin"],
		"threadName": "Family",
		"messages": [
			{"senderName": "Ana Pop", "text": "salut", "timestamp": 1690000000000, "type": "text"},
			{"senderName": "Me", "text": "buna", "timestamp": 1690000010000, "type": "text"}
		]
	}`
	if err := os.WriteFile(filepath.Join(dir, "Family_10.json"), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	st := openStore(t)
	ctx := context.Background()
	stats, err := Import(ctx, st, Options{Root: dir, Me: "Me"})
	if err != nil {
		t.Fatal(err)
	}
	want := Stats{Threads: 1, Chats: 1, Messages: 2, FromMe: 1, Contacts: 3, Participants: 3}
	if stats != want {
		t.Fatalf("stats %+v, want %+v", stats, want)
	}
	chat, err := st.Chat(ctx, "fb:archive:10")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Kind != "group" || chat.Name != "Family" || chat.UnreadMessages != 0 {
		t.Fatalf("group chat: %+v", chat)
	}
	participants, err := st.ChatParticipants(ctx, "fb:archive:10")
	if err != nil {
		t.Fatal(err)
	}
	if len(participants) != 3 {
		t.Fatalf("group participants: %+v", participants)
	}
	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:archive:10", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Text != "salut" || msgs[0].SenderID != "p:ana-pop" || msgs[0].FromMe {
		t.Fatalf("group messages: %+v", msgs)
	}
	if !msgs[1].FromMe || msgs[1].SenderID != "p:me" || msgs[1].Text != "buna" {
		t.Fatalf("own group message: %+v", msgs[1])
	}
}

func TestAssignIDsKeepsCollidingSenders(t *testing.T) {
	msgs := []message{
		{Sender: "Ana", TS: 1000, Text: "one", Kind: "text"},
		{Sender: "Ana", TS: 1000, Text: "two", Kind: "text"},
		{Sender: "Ana 2", TS: 1000, Text: "three", Kind: "text"},
	}
	assignIDs(msgs)
	assignIDs(msgs)
	byText := map[string]string{}
	seen := map[string]string{}
	for _, m := range msgs {
		if prev, ok := seen[m.ID]; ok {
			t.Fatalf("id %s used by %q and %q", m.ID, prev, m.Text)
		}
		seen[m.ID] = m.Text
		byText[m.Text] = m.ID
	}
	if byText["one"] != "1000-ana" || byText["three"] != "1000-ana-2" || byText["two"] != "1000-ana-2#2" {
		t.Fatalf("ids: %+v", byText)
	}

	st := openStore(t)
	ctx := context.Background()
	data := threadData{
		ChatID: "fb:inbox/collision", Name: "Ana", Kind: "individual",
		Participants: []string{"Sam Rivers", "Ana", "Ana 2"},
		Messages:     msgs,
	}
	if _, err := writeThread(ctx, st, data, "Sam Rivers", map[string]bool{}, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := writeThread(ctx, st, data, "Sam Rivers", map[string]bool{}, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	stored, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:inbox/collision", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 3 {
		t.Fatalf("stored messages: %+v", stored)
	}
	got := map[string]bool{}
	for _, m := range stored {
		got[m.Text] = true
	}
	if !got["one"] || !got["two"] || !got["three"] {
		t.Fatalf("texts: %+v", stored)
	}
}
