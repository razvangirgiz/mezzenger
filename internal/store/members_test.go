package store

import (
	"context"
	"errors"
	"testing"
)

func TestGroupMembersRoundTrip(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "g", Kind: "group", Name: "Family", LiveJID: "999@g.us"}))
	must(t, s.UpsertContact(ctx, "fbp:222", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "fbp:333", "username"))
	must(t, s.ReplaceGroupMembers(ctx, "g", []Contact{
		{ID: "fbp:222", Name: "Ana Pop", Admin: true},
		{ID: "fbp:333", Name: "333"},
		{ID: "fbp:222", Admin: false},
	}))
	got, err := s.GroupMembers(ctx, "g")
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("members: %+v", got)
	}
	byID := map[string]Contact{}
	for _, member := range got {
		byID[member.ID] = member
	}
	if byID["fbp:222"].Name != "Ana Pop" || !byID["fbp:222"].Admin {
		t.Fatalf("admin: %+v", byID["fbp:222"])
	}
	if byID["fbp:333"].Admin {
		t.Fatalf("second: %+v", byID["fbp:333"])
	}

	must(t, s.ReplaceGroupMembers(ctx, "g", nil))
	got, err = s.GroupMembers(ctx, "g")
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("empty replace wiped the roster: %+v", got)
	}

	must(t, s.UpsertGroupMember(ctx, "g", Contact{ID: "fbp:444", Name: "Ion"}))
	must(t, s.SetGroupMemberAdmin(ctx, "g", "fbp:444", true))
	must(t, s.UpsertGroupMember(ctx, "g", Contact{ID: "fbp:444"}))
	got, err = s.GroupMembers(ctx, "g")
	must(t, err)
	var ion Contact
	for _, member := range got {
		if member.ID == "fbp:444" {
			ion = member
		}
	}
	if !ion.Admin {
		t.Fatalf("admin flag cleared by a join: %+v", got)
	}
	must(t, s.SetGroupMemberAdmin(ctx, "g", "fbp:444", false))
	must(t, s.RemoveGroupMember(ctx, "g", "fbp:333"))
	got, err = s.GroupMembers(ctx, "g")
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("after remove: %+v", got)
	}
	for _, member := range got {
		if member.ID == "fbp:333" {
			t.Fatalf("removed member still present: %+v", got)
		}
		if member.ID == "fbp:444" && member.Admin {
			t.Fatalf("demote did not stick: %+v", member)
		}
	}
}

func TestSeenGroupSenders(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "g", Kind: "group", Name: "Transport"}))
	must(t, s.UpsertContact(ctx, "ana", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "mihai", "Mihai"))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "g", ID: "1", SenderID: "mihai", TS: 2, Text: "b", Kind: "text"},
		{ChatID: "g", ID: "2", SenderID: "ana", TS: 3, Text: "a", Kind: "text"},
		{ChatID: "g", ID: "3", SenderID: "ana", TS: 4, Text: "c", Kind: "text"},
	}))
	got, err := s.SeenGroupSenders(ctx, "g")
	must(t, err)
	if len(got) != 2 || got[0].ID != "ana" || got[1].ID != "mihai" || got[0].Admin || got[1].Admin {
		t.Fatalf("senders: %+v", got)
	}
}

func TestFindGroup(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{
		ID: "fb:live:group:900000000000001@g.us", Kind: "group", Name: "Group: Sam Rivers",
		LiveJID: "900000000000001@g.us", LastActivity: 20,
	}))
	must(t, s.UpsertChat(ctx, Chat{ID: "fam", Kind: "group", Name: "Family", LastActivity: 10}))
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", Name: "Ana"}))
	must(t, s.UpsertChat(ctx, Chat{ID: "other", Kind: "group", Name: "Other family chat", LastActivity: 5}))

	chat, err := s.FindGroup(ctx, "fb:live:group:900000000000001@g.us")
	must(t, err)
	if chat.Name != "Group: Sam Rivers" {
		t.Fatalf("by id: %+v", chat)
	}
	chat, err = s.FindGroup(ctx, "900000000000001@g.us")
	must(t, err)
	if chat.ID != "fb:live:group:900000000000001@g.us" {
		t.Fatalf("by jid: %+v", chat)
	}
	chat, err = s.FindGroup(ctx, "Sam Rivers")
	must(t, err)
	if chat.ID != "fb:live:group:900000000000001@g.us" {
		t.Fatalf("by placeholder: %+v", chat)
	}
	chat, err = s.FindGroup(ctx, "family")
	must(t, err)
	if chat.ID != "fam" {
		t.Fatalf("exact name wins over a longer one: %+v", chat)
	}
	if _, err = s.FindGroup(ctx, "ana"); !errors.Is(err, ErrNotGroup) {
		t.Fatalf("individual: %v", err)
	}
	if _, err = s.FindGroup(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	must(t, s.UpsertChat(ctx, Chat{ID: "fam2", Kind: "group", Name: "Family", LastActivity: 1}))
	_, err = s.FindGroup(ctx, "Family")
	var amb *AmbiguousGroupError
	if !errors.As(err, &amb) || amb.N != 2 {
		t.Fatalf("ambiguous: %v", err)
	}
}

func TestImproveGroupNameReplacesPlaceholder(t *testing.T) {
	s, ctx := open(t), context.Background()
	id := "fb:live:group:900000000000001@g.us"
	must(t, s.UpsertChat(ctx, Chat{
		ID: id, Kind: "group", Name: "Group: Sam Rivers", LiveJID: "900000000000001@g.us",
	}))
	must(t, s.UpsertContact(ctx, "fbp:1", "Sam Rivers"))
	must(t, s.UpsertContact(ctx, "fbp:2", "Someone"))
	must(t, s.ReplaceGroupMembers(ctx, id, []Contact{{ID: "fbp:1"}, {ID: "fbp:2"}}))
	improve := func(name string, want bool) {
		t.Helper()
		changed, err := s.ImproveGroupName(ctx, id, name)
		must(t, err)
		if changed != want {
			t.Fatalf("ImproveGroupName(%q) changed=%v, want %v", name, changed, want)
		}
	}
	improve("username", false)
	improve("Group: Someone", true)
	chat, err := s.Chat(ctx, id)
	must(t, err)
	if chat.Name != "Group: Someone" {
		t.Fatalf("placeholder to placeholder: %q", chat.Name)
	}
	improve("Adopters", true)
	improve("Group: Sam Rivers", false)
	chat, err = s.Chat(ctx, id)
	must(t, err)
	if chat.Name != "Adopters" {
		t.Fatalf("real title was replaced: %q", chat.Name)
	}
	improve("Adopters UK", true)
	improve("Adopters UK", false)
	chat, err = s.Chat(ctx, id)
	must(t, err)
	if chat.Name != "Adopters UK" {
		t.Fatalf("rename: %q", chat.Name)
	}
}

func TestRealTitleShapedLikeGeneratedIsKept(t *testing.T) {
	s, ctx := open(t), context.Background()
	id := "fb:live:group:77@g.us"
	must(t, s.UpsertContact(ctx, "fbp:1", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "fbp:2", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: id, Kind: "group", Name: "Group: Weekend", LiveJID: "77@g.us"}))
	must(t, s.ReplaceGroupMembers(ctx, id, []Contact{{ID: "fbp:1"}, {ID: "fbp:2"}}))

	chat, err := s.Chat(ctx, id)
	must(t, err)
	if generated, err := s.GeneratedGroupTitle(ctx, chat); err != nil || generated {
		t.Fatalf("Group: Weekend judged generated: %v %v", generated, err)
	}
	if changed, err := s.ImproveGroupName(ctx, id, "Group: Ana Pop, Ion"); err != nil || changed {
		t.Fatalf("generated name replaced a real title: %v %v", changed, err)
	}
	must(t, s.UpsertChat(ctx, Chat{ID: id, Kind: "group", Name: "Group: Ana Pop", LiveJID: "77@g.us"}))
	groups, err := s.PlaceholderLiveGroups(ctx)
	must(t, err)
	if len(groups) != 0 {
		t.Fatalf("real title listed for repair: %+v", groups)
	}
	if chat, _ = s.Chat(ctx, id); chat.Name != "Group: Weekend" {
		t.Fatalf("real title replaced: %q", chat.Name)
	}

	// The same shape made of roster names (or "Group <jid>") is generated.
	for _, name := range []string{"Group: Ana Pop, ion", "Group 77", "Group: 2"} {
		if !generatedGroupTitle(name, "77", []Contact{{ID: "fbp:1", Name: "Ana Pop"}, {ID: "fbp:2", Name: "Ion"}}) {
			t.Fatalf("%q should be generated", name)
		}
	}
	if generatedGroupTitle("Group: Ana Pop, Weekend", "77", []Contact{{ID: "fbp:1", Name: "Ana Pop"}}) {
		t.Fatal("a title naming someone outside the roster is real")
	}
}

func TestGroupMembersMigrationFromV9(t *testing.T) {
	path := t.TempDir() + "/v9.db"
	s := openAt(t, path)
	ctx := context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "g", Kind: "group", Name: "Family"}))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "g", ID: "1", SenderID: "ana", TS: 10, Text: "salut", Kind: "text"}}))
	if _, err := s.db.Exec(`DROP TABLE group_members; PRAGMA user_version = 9`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	got, err := reopened.Messages(ctx, MessageRange{ChatID: "g", Limit: 10})
	must(t, err)
	if len(got) != 1 || got[0].Text != "salut" {
		t.Fatalf("message after upgrade: %+v", got)
	}
	must(t, reopened.ReplaceGroupMembers(ctx, "g", []Contact{{ID: "ana", Admin: true}}))
	members, err := reopened.GroupMembers(ctx, "g")
	must(t, err)
	if len(members) != 1 || !members[0].Admin {
		t.Fatalf("roster after upgrade: %+v", members)
	}
	if err = addGroupMembers(reopened.db.w); err != nil {
		t.Fatal(err)
	}
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version %d, want %d", version, schemaVersion)
	}
}
