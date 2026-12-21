package live

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestGroupDisplayNameLeavesUsOut(t *testing.T) {
	syncer := NewSyncer(context.Background(), nil, 111, "Sam Me", nil, nil, zerolog.Nop())
	group := LiveGroup{JID: "9@g.us", Participants: []store.Contact{
		{ID: "fbp:111", Name: "Sam Me"},
		{ID: "fbp:5", Name: "Ana Pop"},
		{ID: "fbp:6", Name: "sam me"},
		{ID: "fbp:7", Name: "Ion"},
	}}
	// fbp:6 is someone else who shares our name: kept, because we match by id.
	if got := syncer.groupDisplayName(group); got != "Group: Ana Pop, sam me, Ion" {
		t.Fatalf("fallback name: %q", got)
	}
	// Without an id, the name is all there is to go on.
	noID := LiveGroup{JID: "9@g.us", Participants: []store.Contact{{Name: "Sam Me"}, {ID: "fbp:5", Name: "Ana Pop"}}}
	if got := syncer.groupDisplayName(noID); got != "Group: Ana Pop" {
		t.Fatalf("fallback without ids: %q", got)
	}
}

func TestRepairNamesRebuildsOnlyGeneratedGroupNames(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.UpsertContact(ctx, "fbp:111", "Sam Me"))
	must(st.UpsertContact(ctx, "fbp:5", "Ana Pop"))
	members := []store.Contact{{ID: "fbp:111"}, {ID: "fbp:5"}}
	must(st.UpsertChat(ctx, store.Chat{ID: "fb:live:group:9@g.us", Kind: "group", Name: "Group: Sam Me, Ana Pop", LiveJID: "9@g.us"}))
	must(st.ReplaceGroupMembers(ctx, "fb:live:group:9@g.us", members))
	must(st.UpsertChat(ctx, store.Chat{ID: "fb:live:group:10@g.us", Kind: "group", Name: "Group trip Bali", LiveJID: "10@g.us"}))
	must(st.ReplaceGroupMembers(ctx, "fb:live:group:10@g.us", members))

	syncer := NewSyncer(ctx, st, 111, "Sam Me", nil, nil, zerolog.Nop())
	stats, err := syncer.RepairNames(ctx, nil)
	must(err)
	if stats.GroupsRenamed != 1 {
		t.Fatalf("groups renamed: %d", stats.GroupsRenamed)
	}
	if chat, _ := st.Chat(ctx, "fb:live:group:9@g.us"); chat.Name != "Group: Ana Pop" {
		t.Fatalf("generated name: %q", chat.Name)
	}
	if chat, _ := st.Chat(ctx, "fb:live:group:10@g.us"); chat.Name != "Group trip Bali" {
		t.Fatalf("real title changed: %q", chat.Name)
	}
	again, err := syncer.RepairNames(ctx, nil)
	must(err)
	if again.GroupsRenamed != 0 {
		t.Fatalf("repair is not idempotent: %+v", again)
	}
}

type countingProfiles struct {
	calls int
	name  string
	err   error
}

func (p *countingProfiles) ContactName(context.Context, int64) (string, error) {
	p.calls++
	return p.name, p.err
}

func TestProfileLookupBacksOff(t *testing.T) {
	if got := profileBackoff(unknownRetry, unknownRetryMax, 0); got != time.Hour {
		t.Fatalf("first miss: %s", got)
	}
	if got := profileBackoff(unknownRetry, unknownRetryMax, 2); got != 4*time.Hour {
		t.Fatalf("third miss: %s", got)
	}
	if got := profileBackoff(unknownRetry, unknownRetryMax, 10); got != 24*time.Hour {
		t.Fatalf("cap: %s", got)
	}
	if got := profileBackoff(lookupFailRetry, lookupFailRetryMax, 10); got != time.Hour {
		t.Fatalf("failure cap: %s", got)
	}

	ctx := context.Background()
	profiles := &countingProfiles{}
	syncer := NewSyncer(ctx, testStore(t), 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetProfiles(profiles)
	for i := 0; i < 3; i++ {
		if name, _ := syncer.lookupContactName(ctx, 5); name != "" {
			t.Fatalf("name: %q", name)
		}
	}
	if profiles.calls != 1 {
		t.Fatalf("nameless person looked up %d times", profiles.calls)
	}
	hit := syncer.profileCache[5]
	if hit.misses != 1 || time.Until(hit.until) < 59*time.Minute {
		t.Fatalf("negative cache: %+v", hit)
	}
	// An expired miss is retried and the next wait doubles.
	syncer.profileCache[5] = profileHit{misses: 1}
	_, _ = syncer.lookupContactName(ctx, 5)
	if hit = syncer.profileCache[5]; hit.misses != 2 || time.Until(hit.until) < 119*time.Minute {
		t.Fatalf("second miss: %+v", hit)
	}

	failing := &countingProfiles{err: errors.New("offline")}
	syncer.SetProfiles(failing)
	syncer.profileCache[6] = profileHit{fails: 3}
	_, _ = syncer.lookupContactName(ctx, 6)
	if hit = syncer.profileCache[6]; hit.fails != 4 || time.Until(hit.until) < 15*time.Minute {
		t.Fatalf("failure backoff: %+v", hit)
	}
}
