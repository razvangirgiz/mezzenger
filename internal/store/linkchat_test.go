package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func seedLinkableIndividual(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for _, c := range []Contact{
		{ID: "p:me", Name: "Me"}, {ID: "p:ana", Name: "Ana Pop"}, {ID: "fbp:222", Name: "Ana Pop"},
	} {
		must(t, s.UpsertContact(ctx, c.ID, c.Name))
	}
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:ana", Kind: "individual", Name: "Ana Pop", LastActivity: 100}))
	must(t, s.UpsertParticipants(ctx, "fb:archive:ana", []Contact{{ID: "p:ana", Name: "Ana Pop"}, {ID: "p:me", Name: "Me"}}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "fb:archive:ana", ID: "1000-ana", SenderID: "p:ana", TS: 1000, Text: "old", Kind: "text"},
		{ChatID: "fb:archive:ana", ID: "1001-me", SenderID: "p:me", FromMe: true, TS: 1001, Text: "answer", Kind: "text"},
	}))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana Pop", FBThreadKey: 222, LastActivity: 2000}))
	must(t, s.UpsertParticipants(ctx, "fb:live:222", []Contact{{ID: "fbp:222", Name: "Ana Pop"}}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "fb:live:222", ID: "7523414462639260033", SenderID: "fbp:222", TS: 2000, Text: "new", Kind: "text"},
	}))
}

func TestLinkChatMergesConfirmedLiveChat(t *testing.T) {
	s, ctx := open(t), context.Background()
	seedLinkableIndividual(t, s)
	draft, err := s.SaveReplyDraft(ctx, 0, 0, "fb:live:222", "hold")
	must(t, err)
	_, err = s.QueueDownload(ctx, "fb:live:222", "7523414462639260033", "e2ee", []byte(`{"files":[]}`), 0)
	must(t, err)

	preview, err := s.ChatLinkPreview(ctx, "fb:archive:ana", "fb:live:222")
	must(t, err)
	if preview.ArchiveMessages != 2 || preview.LiveMessages != 1 || !strings.Contains(preview.Describe(), "Facebook id 222") {
		t.Fatalf("preview: %+v\n%s", preview, preview.Describe())
	}
	result, err := s.LinkChat(ctx, "fb:archive:ana", "fb:live:222")
	must(t, err)
	if result.ChatID != "fb:archive:ana" || result.MergedChatID != "fb:live:222" || result.MovedMessages != 1 {
		t.Fatalf("result: %+v", result)
	}
	if len(result.IdentityLinks) != 1 || result.IdentityLinks[0].From != "p:ana" || result.IdentityLinks[0].To != "fbp:222" {
		t.Fatalf("identity links: %+v", result.IdentityLinks)
	}
	chat, err := s.Chat(ctx, "fb:archive:ana")
	must(t, err)
	if chat.FBThreadKey != 222 || !chat.LinkConfirmed {
		t.Fatalf("confirmed archive link: %+v", chat)
	}
	if _, err = s.Chat(ctx, "fb:live:222"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("live chat still exists: %v", err)
	}
	msgs, err := s.Messages(ctx, MessageRange{ChatID: "fb:archive:ana", Limit: 10})
	must(t, err)
	if len(msgs) != 3 {
		t.Fatalf("merged messages: %+v", msgs)
	}
	draft, err = s.ReplyDraft(ctx, draft.ID)
	must(t, err)
	if draft.ChatID != "fb:archive:ana" {
		t.Fatalf("draft did not move: %+v", draft)
	}
	download, err := s.Download(ctx, "fb:archive:ana", "7523414462639260033")
	must(t, err)
	if download.ChatID != "fb:archive:ana" {
		t.Fatalf("download did not move: %+v", download)
	}
	if got := s.CanonicalContactID("p:ana"); got != "fbp:222" {
		t.Fatalf("canonical contact: %q", got)
	}
	var sender string
	must(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id = '1000-ana'`).Scan(&sender))
	if sender != "fbp:222" {
		t.Fatalf("archive sender after identity merge: %q", sender)
	}
}

func TestLinkChatDoesNotMergeIdentitySharedByArchiveChats(t *testing.T) {
	s, ctx := open(t), context.Background()
	seedLinkableIndividual(t, s)
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:ana-duplicate", Kind: "individual", Name: "Ana Pop", LastActivity: 90}))
	must(t, s.UpsertParticipants(ctx, "fb:archive:ana-duplicate", []Contact{{ID: "p:ana", Name: "Ana Pop"}}))

	result, err := s.LinkChat(ctx, "fb:archive:ana", "fb:live:222")
	must(t, err)
	if len(result.IdentityLinks) != 0 {
		t.Fatalf("ambiguous archive identity merged: %+v", result.IdentityLinks)
	}
	if got := s.CanonicalContactID("p:ana"); got != "p:ana" {
		t.Fatalf("ambiguous archive identity became %q", got)
	}
	var sender string
	must(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id = '1000-ana'`).Scan(&sender))
	if sender != "p:ana" {
		t.Fatalf("archive history was reassigned to %q", sender)
	}
	chat, err := s.Chat(ctx, "fb:archive:ana")
	must(t, err)
	if chat.FBThreadKey != 222 || !chat.LinkConfirmed {
		t.Fatalf("ambiguous identity blocked the confirmed chat link: %+v", chat)
	}
}

func TestLiveMessageAfterLinkCannotUseDeletedChat(t *testing.T) {
	s, ctx := open(t), context.Background()
	seedLinkableIndividual(t, s)
	_, err := s.LinkChat(ctx, "fb:archive:ana", "fb:live:222")
	must(t, err)

	late := []Message{{ChatID: "fb:live:222", ID: "late", SenderID: "fbp:222", TS: 3000, Text: "late", Kind: "text"}}
	if err = s.UpsertLiveMessages(ctx, late); !errors.Is(err, ErrNotFound) {
		t.Fatalf("announced live write into a deleted chat: %v", err)
	}
	if err = s.UpsertUnannouncedLiveMessages(ctx, late); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unannounced live write into a deleted chat: %v", err)
	}
	if _, err = s.Message(ctx, "fb:live:222", "late"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("late message was orphaned in the deleted chat: %v", err)
	}
}

func TestLinkChatMergesGroupWithoutIdentityMerge(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:family", Kind: "group", Name: "Family", LastActivity: 100}))
	must(t, s.UpsertParticipants(ctx, "fb:archive:family", []Contact{{ID: "p:ana", Name: "Ana"}}))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:group:999@g.us", Kind: "group", Name: "Family", LiveJID: "999@g.us", LastActivity: 200}))
	must(t, s.ReplaceGroupMembers(ctx, "fb:live:group:999@g.us", []Contact{{ID: "fbp:222", Name: "Ana"}}))

	result, err := s.LinkChat(ctx, "fb:archive:family", "fb:live:group:999@g.us")
	must(t, err)
	if len(result.IdentityLinks) != 0 {
		t.Fatalf("group link merged people: %+v", result.IdentityLinks)
	}
	chat, err := s.Chat(ctx, "fb:archive:family")
	must(t, err)
	if chat.LiveJID != "999@g.us" || !chat.LinkConfirmed {
		t.Fatalf("confirmed group link: %+v", chat)
	}
	members, err := s.GroupMembers(ctx, "fb:archive:family")
	must(t, err)
	if len(members) != 1 || members[0].ID != "fbp:222" {
		t.Fatalf("group roster: %+v", members)
	}
	if got := s.CanonicalContactID("p:ana"); got != "p:ana" {
		t.Fatalf("group participant identity merged: %q", got)
	}
}

func TestLinkChatConfirmedRefusesChangedDestination(t *testing.T) {
	s, ctx := open(t), context.Background()
	seedLinkableIndividual(t, s)
	preview, err := s.ChatLinkPreview(ctx, "fb:archive:ana", "fb:live:222")
	must(t, err)
	must(t, s.SetThreadKey(ctx, "fb:live:222", 223))
	if _, err = s.LinkChatConfirmed(ctx, preview); err == nil || !strings.Contains(err.Error(), "changed after confirmation") {
		t.Fatalf("changed destination accepted: %v", err)
	}
	archive, err := s.Chat(ctx, "fb:archive:ana")
	must(t, err)
	if archive.FBThreadKey != 0 || archive.LinkConfirmed {
		t.Fatalf("changed destination still merged: %+v", archive)
	}
	if _, err = s.Chat(ctx, "fb:live:222"); err != nil {
		t.Fatalf("live chat removed after refused merge: %v", err)
	}
}

func TestLinkConfirmationFollowsExactDestination(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:family", Kind: "group", Name: "Family"}))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:group:999@g.us", Kind: "group", Name: "Family", LiveJID: "999@g.us"}))
	_, err := s.LinkChat(ctx, "fb:archive:family", "fb:live:group:999@g.us")
	must(t, err)
	must(t, s.SetThreadKey(ctx, "fb:archive:family", 999))
	chat, err := s.Chat(ctx, "fb:archive:family")
	must(t, err)
	if !chat.LinkConfirmed {
		t.Fatalf("compatible thread key revoked confirmation: %+v", chat)
	}
	must(t, s.SetLiveJID(ctx, "fb:archive:family", "1000@g.us"))
	chat, err = s.Chat(ctx, "fb:archive:family")
	must(t, err)
	if chat.LinkConfirmed {
		t.Fatalf("replacement live address kept confirmation: %+v", chat)
	}
}

func TestLinkConfirmationDoesNotSurviveANewAssociation(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:ana", Kind: "individual", Name: "Ana"}))
	_, err := s.db.Exec(`UPDATE chats SET link_confirmed = 1 WHERE id = 'fb:archive:ana'`)
	must(t, err)
	must(t, s.SetThreadKey(ctx, "fb:archive:ana", 222))
	chat, err := s.Chat(ctx, "fb:archive:ana")
	must(t, err)
	if chat.LinkConfirmed {
		t.Fatalf("a newly stored association kept confirmation it never proved: %+v", chat)
	}
}

func TestLinkChatValidation(t *testing.T) {
	s, ctx := open(t), context.Background()
	seedLinkableIndividual(t, s)
	if _, err := s.LinkChat(ctx, "fb:archive:ana", "fb:archive:ana"); err == nil {
		t.Fatal("same chat accepted")
	}
	if _, err := s.LinkChat(ctx, "missing", "fb:live:222"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing archive: %v", err)
	}
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:unlinked", Kind: "individual", Name: "No link"}))
	if _, err := s.LinkChat(ctx, "fb:archive:ana", "fb:live:unlinked"); err == nil || !strings.Contains(err.Error(), "no live Messenger thread key") {
		t.Fatalf("unlinked live chat: %v", err)
	}
	if _, err := s.LinkChat(ctx, "fb:live:222", "fb:archive:ana"); err == nil || !strings.Contains(err.Error(), "is a live conversation") {
		t.Fatalf("reversed live/archive pair: %v", err)
	}
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:other", Kind: "individual", Name: "Other", FBThreadKey: 444}))
	if _, err := s.LinkChat(ctx, "fb:archive:ana", "fb:archive:other"); err == nil || !strings.Contains(err.Error(), "not a separate live conversation") {
		t.Fatalf("non-live second chat: %v", err)
	}
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:group", Kind: "group", Name: "Family"}))
	if _, err := s.LinkChat(ctx, "fb:archive:group", "fb:live:222"); err == nil || !strings.Contains(err.Error(), "kinds differ") {
		t.Fatalf("kind mismatch: %v", err)
	}
	must(t, s.SetThreadKey(ctx, "fb:archive:ana", 333))
	if _, err := s.LinkChat(ctx, "fb:archive:ana", "fb:live:222"); err == nil || !strings.Contains(err.Error(), "already linked") {
		t.Fatalf("linked archive: %v", err)
	}
}

func TestMigrationRevokesUnconfirmedImportedLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "links.db")
	s := openAt(t, path)
	ctx := context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:old", Kind: "individual", Name: "Ana"}))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:111", Kind: "individual", Name: "Live", FBThreadKey: 111}))
	if _, err := s.db.Exec(`
		UPDATE chats SET fb_thread_key = 222, live_jid = '999@g.us' WHERE id = 'fb:archive:old';
		ALTER TABLE chats DROP COLUMN link_confirmed;
		PRAGMA user_version = 18`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	archive, err := reopened.Chat(ctx, "fb:archive:old")
	must(t, err)
	if archive.FBThreadKey != 0 || archive.LiveJID != "" || archive.LinkConfirmed {
		t.Fatalf("unconfirmed imported link survived migration: %+v", archive)
	}
	live, err := reopened.Chat(ctx, "fb:live:111")
	must(t, err)
	if live.FBThreadKey != 111 {
		t.Fatalf("authoritative live link was revoked: %+v", live)
	}
	var version int
	must(t, reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version))
	if version != schemaVersion {
		t.Fatalf("schema version %d", version)
	}
}
