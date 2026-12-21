package store

import (
	"context"
	"testing"
)

// seedSplitPerson builds the case found in the real archive: one person known
// as an archive id (p:harriet-cole) in an archive one-to-one chat that
// already carries their Facebook thread key, and as a live id
// (fbp:100000000000077) that also produced a phantom "group" chat whose JID is
// the person's id with @g.us.
func seedSplitPerson(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	must(t, s.UpsertContact(ctx, "p:sam", "Sam"))
	must(t, s.UpsertContact(ctx, "p:harriet-cole", "Harriet Cole"))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:archive:130", Kind: "individual", Name: "Harriet Cole", LastActivity: 300}))
	must(t, s.SetThreadKey(ctx, "fb:archive:130", 100000000000077))
	_, err := s.db.Exec(`UPDATE chats SET link_confirmed = 1 WHERE id = 'fb:archive:130'`)
	must(t, err)
	must(t, s.UpsertParticipants(ctx, "fb:archive:130", []Contact{{ID: "p:harriet-cole", Name: "Harriet Cole"}, {ID: "p:sam", Name: "Sam"}}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "fb:archive:130", ID: "a1", SenderID: "p:harriet-cole", TS: 100, Text: "Hello, is the puppy still available for adoption?", Kind: "text"},
		{ChatID: "fb:archive:130", ID: "a2", SenderID: "p:sam", FromMe: true, TS: 200, Text: "Yes, I will send you the photos tomorrow.", Kind: "text"},
		{ChatID: "fb:archive:130", ID: "a3", SenderID: "p:harriet-cole", TS: 300, Text: "Great, when is the next transport to the UK?", Kind: "text"},
	}))
	must(t, s.MarkRead(ctx, "fb:archive:130", 200))
	_, err = s.SetContactTag(ctx, "p:harriet-cole", "adoptator")
	must(t, err)

	must(t, s.UpsertContact(ctx, "fbp:100000000000077", "Harriet Cole"))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:group:100000000000077@g.us", Kind: "group", Name: "Group 100000000000077"}))
	must(t, s.SetLiveJID(ctx, "fb:live:group:100000000000077@g.us", "100000000000077@g.us"))
	must(t, s.ReplaceGroupMembers(ctx, "fb:live:group:100000000000077@g.us", []Contact{{ID: "fbp:100000000000077", Name: "Harriet Cole"}}))
}

func countRows(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	must(t, s.db.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&n))
	return n
}

func TestLinkIdentitiesRequiresConfirmedChatLink(t *testing.T) {
	s, ctx := open(t), context.Background()
	seedSplitPerson(t, s)
	_, err := s.db.Exec(`UPDATE chats SET link_confirmed = 0 WHERE id = 'fb:archive:130'`)
	must(t, err)
	links, err := s.LinkIdentities(ctx)
	must(t, err)
	if len(links) != 0 || s.CanonicalContactID("p:harriet-cole") != "p:harriet-cole" {
		t.Fatalf("unconfirmed chat link merged an identity: %+v", links)
	}
}

func TestRepairAndLinkSplitPerson(t *testing.T) {
	s, ctx := open(t), context.Background()
	seedSplitPerson(t, s)
	messages := countRows(t, s, "messages")

	for round := 0; round < 2; round++ {
		repairs, err := s.RepairLiveChats(ctx)
		must(t, err)
		links, err := s.LinkIdentities(ctx)
		must(t, err)
		if round == 1 && (len(repairs) != 0 || len(links) != 0) {
			t.Fatalf("second run changed data: %+v %+v", repairs, links)
		}
	}
	if got := countRows(t, s, "messages"); got != messages {
		t.Fatalf("messages %d -> %d", messages, got)
	}
	if _, err := s.Chat(ctx, "fb:live:group:100000000000077@g.us"); err == nil {
		t.Fatal("phantom group chat still exists")
	}
	var groups int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE kind = 'group'`).Scan(&groups))
	if groups != 0 {
		t.Fatalf("%d group chats left", groups)
	}
	if got := s.CanonicalContactID("p:harriet-cole"); got != "fbp:100000000000077" {
		t.Fatalf("canonical id = %q", got)
	}
	var senders int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE sender_id = 'p:harriet-cole'`).Scan(&senders))
	if senders != 0 {
		t.Fatalf("%d messages still carry the old id", senders)
	}

	profile, err := s.GetContactProfile(ctx, "p:harriet-cole")
	must(t, err)
	if profile.ID != "fbp:100000000000077" || len(profile.MergedIDs) != 1 || profile.MergedIDs[0] != "p:harriet-cole" {
		t.Fatalf("profile: id=%s merged=%v", profile.ID, profile.MergedIDs)
	}
	if len(profile.Chats) != 1 || profile.Chats[0].ID != "fb:archive:130" {
		t.Fatalf("chats: %+v", profile.Chats)
	}
	if len(profile.Tags) != 1 || profile.Tags[0].Tag.String() != "adoptator" {
		t.Fatalf("tag lost in merge: %+v", profile.Tags)
	}

	// Unread is one message (a3) in every view.
	chats, err := s.ListChats(ctx, "", "", ChatCursor{}, 50)
	must(t, err)
	listUnread := -1
	for _, c := range chats {
		if c.ID == "fb:archive:130" {
			listUnread = c.UnreadMessages
		}
	}
	digest, err := s.Digest(ctx, 50)
	must(t, err)
	digestUnread := -1
	for _, c := range digest {
		if c.ID == "fb:archive:130" {
			digestUnread = c.UnreadMessages
		}
	}
	if listUnread != 1 || digestUnread != 1 || profile.Signals.UnreadMessages != 1 {
		t.Fatalf("unread list=%d digest=%d contact=%d", listUnread, digestUnread, profile.Signals.UnreadMessages)
	}

	// Later writes under the old id land on the merged contact.
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "fb:archive:130", ID: "a4", SenderID: "p:harriet-cole", TS: 400, Text: "ok", Kind: "text"}}))
	_, _, err = s.SetContactNote(ctx, "p:harriet-cole", "met at the shelter")
	must(t, err)
	var sender string
	must(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id = 'a4'`).Scan(&sender))
	if sender != "fbp:100000000000077" {
		t.Fatalf("new message sender = %q", sender)
	}
	if _, err := s.GetContactProfile(ctx, "fbp:100000000000077"); err != nil {
		t.Fatal(err)
	}
}

func TestRepairMergesGroupTwin(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "fbp:1", "Ana"))
	must(t, s.UpsertContact(ctx, "fbp:2", "Bob"))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:555", Kind: "group", Name: "Transport UK", LastActivity: 50}))
	must(t, s.SetThreadKey(ctx, "fb:live:555", 555))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "fb:live:555", ID: "m1", SenderID: "fbp:1", TS: 50, Text: "hi", Kind: "text"}}))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:group:555@g.us", Kind: "group", Name: "Group 555", LastActivity: 90}))
	must(t, s.SetLiveJID(ctx, "fb:live:group:555@g.us", "555@g.us"))
	must(t, s.ReplaceGroupMembers(ctx, "fb:live:group:555@g.us", []Contact{{ID: "fbp:1"}, {ID: "fbp:2"}}))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "fb:live:group:555@g.us", ID: "m2", SenderID: "fbp:2", TS: 90, Text: "salut", Kind: "text"}}))

	repairs, err := s.RepairLiveChats(ctx)
	must(t, err)
	if len(repairs) != 1 || repairs[0].To != "fb:live:555" {
		t.Fatalf("repairs: %+v", repairs)
	}
	c, err := s.Chat(ctx, "fb:live:555")
	must(t, err)
	if c.Name != "Transport UK" || c.LiveJID != "555@g.us" || c.LastActivity != 90 {
		t.Fatalf("keeper: %+v", c)
	}
	var n int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_id = 'fb:live:555'`).Scan(&n))
	if n != 2 {
		t.Fatalf("keeper has %d messages", n)
	}
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM group_members WHERE chat_id = 'fb:live:555'`).Scan(&n))
	if n != 2 {
		t.Fatalf("keeper has %d members", n)
	}
	again, err := s.RepairLiveChats(ctx)
	must(t, err)
	if len(again) != 0 {
		t.Fatalf("second repair: %+v", again)
	}
}

func TestFactProposals(t *testing.T) {
	s, ctx := open(t), context.Background()
	seedSplitPerson(t, s)
	_, err := s.LinkIdentities(ctx)
	must(t, err)
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "fb:archive:130", ID: "r1", SenderID: "fbp:100000000000077", TS: 500, Text: "Bună, cățelul mai este disponibil pentru adopție?", Kind: "text"},
		{ChatID: "fb:archive:130", ID: "r2", SenderID: "p:sam", FromMe: true, TS: 600, Text: "Îți trimit mâine pozele și detaliile.", Kind: "text"},
		{ChatID: "fb:archive:130", ID: "r3", SenderID: "fbp:100000000000077", TS: 700, Text: "ok mersi", Kind: "text"},
	}))
	var all []FactProposal
	for _, id := range []string{"r1", "r2", "r3"} {
		_, found, err := s.AutoExtract(ctx, "fb:archive:130", id)
		must(t, err)
		all = append(all, found...)
	}
	kinds := map[FactKind]FactProposal{}
	for _, p := range all {
		if p.ContactID != "fbp:100000000000077" {
			t.Fatalf("proposal for %s", p.ContactID)
		}
		kinds[p.Kind] = p
	}
	if _, ok := kinds[FactAskedAbout]; !ok {
		t.Fatalf("no asked_about from a Romanian adoption question: %+v", all)
	}
	if _, ok := kinds[FactPromised]; !ok {
		t.Fatalf("no promised from a Romanian promise: %+v", all)
	}
	if len(all) != 2 {
		t.Fatalf("short ack proposed something: %+v", all)
	}
	// Running again proposes nothing new.
	again, err := s.ProposeFactsForMessage(ctx, "fb:archive:130", "r1")
	must(t, err)
	if len(again) != 0 {
		t.Fatalf("duplicate proposal: %+v", again)
	}

	accepted, err := s.AcceptFactProposals(ctx, []int64{kinds[FactAskedAbout].ID})
	must(t, err)
	if len(accepted) != 1 || accepted[0].FactID == 0 || accepted[0].Status != ProposalAccepted {
		t.Fatalf("accepted: %+v", accepted)
	}
	twice, err := s.AcceptFactProposals(ctx, []int64{kinds[FactAskedAbout].ID})
	must(t, err)
	if twice[0].FactID != accepted[0].FactID {
		t.Fatal("accepting again made another fact")
	}
	_, err = s.RejectFactProposals(ctx, []int64{kinds[FactPromised].ID})
	must(t, err)
	pending, err := s.ListFactProposals(ctx, "p:harriet-cole", "", 50)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("pending: %+v", pending)
	}
	if _, err := s.ProposeFactsForMessage(ctx, "fb:archive:130", "r2"); err != nil {
		t.Fatal(err)
	}
	pending, err = s.ListFactProposals(ctx, "", "", 50)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("a rejected proposal came back: %+v", pending)
	}
	profile, err := s.GetContactProfile(ctx, "fbp:100000000000077")
	must(t, err)
	found := false
	for _, f := range profile.OpenFacts {
		if f.Kind == FactAskedAbout && f.SourceMessageID == "r1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("accepted fact missing: %+v", profile.OpenFacts)
	}
}

func TestCandidateFactsEnglishTransport(t *testing.T) {
	got := candidateFacts("Can you tell me when the next transport to the UK is?", false, "transport")
	if len(got) == 0 || got[0].kind != FactAskedAbout {
		t.Fatalf("got %+v", got)
	}
	if c := candidateFacts("lol", false, "other"); len(c) != 0 {
		t.Fatalf("short text proposed %+v", c)
	}
}
