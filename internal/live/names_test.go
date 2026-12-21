package live

import (
	"context"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestRealDisplayNameRejectsPlaceholder(t *testing.T) {
	if got := realDisplayName(500000001, " username "); got != "" {
		t.Fatalf("username: %q", got)
	}
	if got := realDisplayName(500000001, "USERNAME"); got != "" {
		t.Fatalf("USERNAME: %q", got)
	}
	if got := realDisplayName(500000001, "Unknown"); got != "" {
		t.Fatalf("Unknown: %q", got)
	}
	if got := realDisplayName(500000001, "500000001"); got != "" {
		t.Fatalf("numeric id: %q", got)
	}
	if got := realDisplayName(500000001, "Clara Dunn"); got != "Clara Dunn" {
		t.Fatalf("real name: %q", got)
	}
}

func TestNamesFromTablePrefersProfileName(t *testing.T) {
	tbl := &table.LSTable{
		LSDeleteThenInsertContact: []*table.LSDeleteThenInsertContact{{
			Id: 500000001, Name: "username", FirstName: "Clara", Username: "clara.d",
		}},
		LSVerifyContactRowExists: []*table.LSVerifyContactRowExists{{
			ContactId: 7, Name: "Ion Pop",
		}},
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{
			ThreadKey: 500000001, ThreadName: "Someone Else", ThreadType: table.ONE_TO_ONE,
		}, {
			ThreadKey: 8, ThreadName: "From Thread", ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE,
		}, {
			ThreadKey: 9, ThreadName: "Family", ThreadType: table.GROUP_THREAD,
		}},
	}
	got := namesFromTable(tbl)
	if got[500000001] != "Clara" {
		t.Fatalf("profile first name: %q", got[500000001])
	}
	if got[7] != "Ion Pop" {
		t.Fatalf("verified contact: %q", got[7])
	}
	if got[8] != "From Thread" {
		t.Fatalf("thread name: %q", got[8])
	}
	if _, ok := got[9]; ok {
		t.Fatalf("group thread was stored as a contact: %q", got[9])
	}
}

func TestNamesFromTableUsesHandleWhenNameIsPlaceholder(t *testing.T) {
	tbl := &table.LSTable{
		LSDeleteThenInsertContact: []*table.LSDeleteThenInsertContact{{
			Id: 500000001, Name: "username", Username: "clara.d",
		}},
	}
	if got := namesFromTable(tbl)[500000001]; got != "clara.d" {
		t.Fatalf("handle: %q", got)
	}
}

func TestSyncerDoesNotStoreUsernamePlaceholder(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(textEvent("500000001", "500000001", false, "username", "salut", "m1"))

	chat, err := st.ChatByThreadKey(ctx, 500000001)
	if err != nil {
		t.Fatal(err)
	}
	if chat.ID != "fb:live:500000001" || chat.Name != "500000001" {
		t.Fatalf("chat: %+v", chat)
	}
	if got := st.ContactName(ctx, "fbp:500000001"); got != "500000001" {
		t.Fatalf("contact: %q", got)
	}
}

func TestSyncerFetchesProfileForUsername(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	profiles := &fakeProfiles{names: map[int64]string{500000001: "Clara Dunn"}}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetProfiles(profiles)
	syncer.HandleEvent(textEvent("500000001", "500000001", false, " username ", "salut", "m1"))

	chat, err := st.ChatByThreadKey(ctx, 500000001)
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Clara Dunn" {
		t.Fatalf("chat name: %q", chat.Name)
	}
	if got := st.ContactName(ctx, "fbp:500000001"); got != "Clara Dunn" {
		t.Fatalf("contact: %q", got)
	}
	if profiles.calls != 1 {
		t.Fatalf("profile calls: %d", profiles.calls)
	}

	syncer.HandleEvent(textEvent("500000001", "500000001", false, "username", "din nou", "m2"))
	if profiles.calls != 1 {
		t.Fatalf("profile was fetched again: %d", profiles.calls)
	}
}

func TestSyncerBackfillsPlaceholderFromLaterName(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:500000001", Kind: "individual", Name: "username", FBThreadKey: 500000001}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(textEvent("500000001", "500000001", false, "Clara Dunn", "salut", "m1"))

	chat, err := st.Chat(ctx, "fb:live:500000001")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Clara Dunn" {
		t.Fatalf("chat name: %q", chat.Name)
	}
	if got := st.ContactName(ctx, "fbp:500000001"); got != "Clara Dunn" {
		t.Fatalf("contact: %q", got)
	}
}

func TestSyncerKeepsRealNameWhenPushIsUsername(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:500000001", Kind: "individual", Name: "Clara Dunn", FBThreadKey: 500000001}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertContact(ctx, "fbp:500000001", "Clara Dunn"); err != nil {
		t.Fatal(err)
	}
	profiles := &fakeProfiles{names: map[int64]string{500000001: "Other"}}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetProfiles(profiles)
	syncer.HandleEvent(textEvent("500000001", "500000001", false, "username", "salut", "m1"))

	chat, err := st.Chat(ctx, "fb:live:500000001")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Clara Dunn" {
		t.Fatalf("chat name: %q", chat.Name)
	}
	if got := st.ContactName(ctx, "fbp:500000001"); got != "Clara Dunn" {
		t.Fatalf("contact: %q", got)
	}
	if profiles.calls != 0 {
		t.Fatalf("profile lookup ran despite a stored name: %d", profiles.calls)
	}
}

func TestApplyTableBackfillsLiveChat(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:500000001", Kind: "individual", Name: "username", FBThreadKey: 500000001}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	err := syncer.ApplyTable(ctx, &table.LSTable{
		LSDeleteThenInsertContact: []*table.LSDeleteThenInsertContact{{
			Id: 500000001, Name: "Clara Dunn",
		}},
		LSUpdateOrInsertThread: []*table.LSUpdateOrInsertThread{{
			ThreadKey: 8, ThreadName: "Ion Pop", ThreadType: table.ONE_TO_ONE,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := st.Chat(ctx, "fb:live:500000001")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Clara Dunn" {
		t.Fatalf("chat: %q", chat.Name)
	}
	if got := st.ContactName(ctx, "fbp:8"); got != "Ion Pop" {
		t.Fatalf("thread contact: %q", got)
	}
}

func TestSyncContactNames(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:500000001", Kind: "individual", Name: "Unknown", FBThreadKey: 500000001}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertContact(ctx, "fbp:500000001", "500000001"); err != nil {
		t.Fatal(err)
	}
	profiles := &fakeProfiles{names: map[int64]string{500000001: "Clara Dunn"}}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetProfiles(profiles)
	if err := syncer.SyncContactNames(ctx); err != nil {
		t.Fatal(err)
	}
	chat, err := st.Chat(ctx, "fb:live:500000001")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Clara Dunn" || st.ContactName(ctx, "fbp:500000001") != "Clara Dunn" {
		t.Fatalf("backfill: chat %q contact %q", chat.Name, st.ContactName(ctx, "fbp:500000001"))
	}
}

func TestSyncerGroupIgnoresUsernamePushName(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	profiles := &fakeProfiles{names: map[int64]string{222: "Clara Dunn"}}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetProfiles(profiles)
	syncer.HandleEvent(groupEvent("999", "222", false, "username", "salut", "g1"))

	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Group: Clara Dunn" {
		t.Fatalf("group chat: %+v", chat)
	}
	if got := st.ContactName(ctx, "fbp:222"); got != "Clara Dunn" {
		t.Fatalf("participant: %q", got)
	}
}

func TestSyncerGroupWithoutProfileSkipsUsername(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(groupEvent("999", "222", false, "username", "salut", "g1"))

	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Group 999" {
		t.Fatalf("group chat: %+v", chat)
	}
	if got := st.ContactName(ctx, "fbp:222"); got == "username" {
		t.Fatal("stored the username placeholder")
	}
}

type fakeProfiles struct {
	names map[int64]string
	calls int
}

func (f *fakeProfiles) ContactName(ctx context.Context, userID int64) (string, error) {
	f.calls++
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name, ok := f.names[userID]
	if !ok {
		return "", context.DeadlineExceeded
	}
	return name, nil
}
