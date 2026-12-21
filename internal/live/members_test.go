package live

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestApplyTableReplacesPlaceholderGroupName(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	const jid = "900000000000001@g.us"
	if err := st.UpsertChat(ctx, store.Chat{
		ID: "fb:live:group:" + jid, Kind: "group", Name: "Group: Sam Rivers", LiveJID: jid,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertContact(ctx, "fbp:222", "Ana Pop"); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	err := syncer.ApplyTable(ctx, &table.LSTable{
		LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{
			ThreadKey: 10, ThreadJID: 900000000000001, ThreadType: table.ENCRYPTED_OVER_WA_GROUP, IsGroupThread: true,
		}},
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{
			ThreadKey: 10, ThreadName: "Adopters", ThreadType: table.ENCRYPTED_OVER_WA_GROUP,
		}},
		LSDeleteThenInsertContact: []*table.LSDeleteThenInsertContact{{
			Id: 222, Name: "username", FirstName: "Ana Pop",
		}},
		LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{{
			ThreadKey: 10, ContactId: 222, Nickname: "username", IsAdmin: true,
		}, {
			ThreadKey: 10, ContactId: 333, Nickname: "Sam Rivers",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := st.ChatByLiveJID(ctx, jid)
	if err != nil {
		t.Fatal(err)
	}
	if chat.ID != "fb:live:group:"+jid || chat.Name != "Adopters" {
		t.Fatalf("group name: %+v", chat)
	}
	if got := st.ContactName(ctx, "fbp:222"); got != "Ana Pop" {
		t.Fatalf("admin contact: %q", got)
	}
	members, err := st.GroupMembers(ctx, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 3 {
		t.Fatalf("roster: %+v", members)
	}
	byID := map[string]store.Contact{}
	for _, member := range members {
		byID[member.ID] = member
	}
	if !byID["fbp:222"].Admin || byID["fbp:222"].Name != "Ana Pop" {
		t.Fatalf("ana: %+v", byID["fbp:222"])
	}
	if byID["fbp:333"].Name != "Sam Rivers" || byID["fbp:333"].Admin {
		t.Fatalf("sam: %+v", byID["fbp:333"])
	}
	if byID["fbp:111"].Name != "Me" || byID["fbp:111"].Admin {
		t.Fatalf("self: %+v", byID["fbp:111"])
	}
}

func TestApplyTableUsernameParticipantFallsBackToID(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	err := syncer.ApplyTable(ctx, &table.LSTable{
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{
			ThreadKey: 999, ThreadName: "username", ThreadType: table.GROUP_THREAD,
		}},
		LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{{
			ThreadKey: 999, ContactId: 222, Nickname: "username",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name == "username" || chat.Name == "Group: username" {
		t.Fatalf("placeholder title stored: %q", chat.Name)
	}
	if got := st.ContactName(ctx, "fbp:222"); got == "username" {
		t.Fatal("stored the username placeholder")
	}
	members, err := st.GroupMembers(ctx, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		if member.ID == "fbp:222" && member.Name != "222" {
			t.Fatalf("numeric fallback: %+v", member)
		}
	}
}

func TestApplyTableRemovesParticipant(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "", nil, nil, zerolog.Nop())
	err := syncer.ApplyTable(ctx, &table.LSTable{
		LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{{
			ThreadKey: 999, ContactId: 222, Nickname: "Ana", IsSuperAdmin: true,
		}, {
			ThreadKey: 999, ContactId: 333, Nickname: "Ion",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = syncer.ApplyTable(ctx, &table.LSTable{
		LSRemoveParticipantFromThread: []*table.LSRemoveParticipantFromThread{{
			ThreadKey: 999, ParticipantId: 333,
		}},
		LSUpdateThreadParticipantAdminStatus: []*table.LSUpdateThreadParticipantAdminStatus{{
			ThreadKey: 999, ContactId: 222, IsAdmin: false,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	members, err := st.GroupMembers(ctx, "fb:live:group:999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || members[0].ID != "fbp:222" || members[0].Admin {
		t.Fatalf("after edit: %+v", members)
	}
}

func TestMembershipEventUpdatesRoster(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(&events.GroupInfo{
		JID:       waTypes.JID{User: "999", Server: waTypes.GroupServer},
		Timestamp: time.UnixMilli(1_700_000_000_000),
		Name:      &waTypes.GroupName{Name: "Adopters"},
		Join:      []waTypes.JID{{User: "222", Server: waTypes.MessengerServer}, {User: "333", Server: waTypes.MessengerServer}},
		Promote:   []waTypes.JID{{User: "222", Server: waTypes.MessengerServer}},
	})
	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Adopters" {
		t.Fatalf("name: %+v", chat)
	}
	members, err := st.GroupMembers(ctx, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 2 {
		t.Fatalf("joined: %+v", members)
	}
	byID := map[string]store.Contact{}
	for _, member := range members {
		byID[member.ID] = member
	}
	if byID["fbp:222"].Name != "222" || !byID["fbp:222"].Admin {
		t.Fatalf("promoted: %+v", byID["fbp:222"])
	}
	if byID["fbp:333"].Admin {
		t.Fatalf("ion admin: %+v", byID["fbp:333"])
	}

	syncer.HandleEvent(&events.GroupInfo{
		JID:    waTypes.JID{User: "999", Server: waTypes.GroupServer},
		Leave:  []waTypes.JID{{User: "333", Server: waTypes.MessengerServer}},
		Demote: []waTypes.JID{{User: "222", Server: waTypes.MessengerServer}},
		Name:   &waTypes.GroupName{Name: "Group: Sam Rivers"},
	})
	chat, err = st.Chat(ctx, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Adopters" {
		t.Fatalf("placeholder replaced a real title: %q", chat.Name)
	}
	members, err = st.GroupMembers(ctx, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || members[0].ID != "fbp:222" || members[0].Admin {
		t.Fatalf("after leave: %+v", members)
	}
}

func TestSyncGroupsStoresAdminAndKeepsRealName(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertContact(ctx, "fbp:222", "Ana Pop"); err != nil {
		t.Fatal(err)
	}
	groups := &fakeGroups{groups: []LiveGroup{{
		JID: "999@g.us", Name: "Adopters",
		Participants: []store.Contact{
			{ID: "fbp:222", Name: "username", Kind: "contact", Admin: true},
			{ID: "fbp:333", Name: "Sam Rivers", Kind: "contact"},
		},
	}}}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, groups, zerolog.Nop())
	if err := syncer.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Adopters" {
		t.Fatalf("name: %+v", chat)
	}
	if got := st.ContactName(ctx, "fbp:222"); got != "Ana Pop" {
		t.Fatalf("real name replaced: %q", got)
	}
	members, err := st.GroupMembers(ctx, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]store.Contact{}
	for _, member := range members {
		byID[member.ID] = member
	}
	if byID["fbp:222"].Name != "Ana Pop" || !byID["fbp:222"].Admin {
		t.Fatalf("ana: %+v", byID["fbp:222"])
	}
	if byID["fbp:333"].Name != "Sam Rivers" || byID["fbp:333"].Admin {
		t.Fatalf("sam: %+v", byID["fbp:333"])
	}
	if byID["fbp:111"].Name != "Me" {
		t.Fatalf("self: %+v", byID["fbp:111"])
	}
}
