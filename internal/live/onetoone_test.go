package live

import (
	"context"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

// A one-to-one thread whose participants arrive through the group roster table
// must not become a "<id>@g.us" group chat.
func TestApplyTableSkipsOneToOneThreads(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	const typed, untyped = int64(100000000000077), int64(100000000000042)
	err := syncer.ApplyTable(ctx, &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{ThreadKey: typed, ThreadType: table.ONE_TO_ONE}},
		LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{
			{ThreadKey: typed, ContactId: typed},
			{ThreadKey: typed, ContactId: 111},
			// No thread type at all: only the other person and me.
			{ThreadKey: untyped, ContactId: untyped},
			{ThreadKey: untyped, ContactId: 111},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"100000000000077@g.us", "100000000000042@g.us"} {
		if chat, err := st.ChatByLiveJID(ctx, key); err == nil {
			t.Fatalf("one-to-one thread stored as group: %+v", chat)
		}
	}
}

// A real group with the same shape but a name is still a group.
func TestApplyTableKeepsNamedSmallGroup(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	err := syncer.ApplyTable(ctx, &table.LSTable{
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{
			ThreadKey: 77, ThreadName: "Transport UK", ThreadType: table.GROUP_THREAD,
		}},
		LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{
			{ThreadKey: 77, ContactId: 222}, {ThreadKey: 77, ContactId: 111},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ChatByLiveJID(ctx, "77@g.us"); err != nil {
		t.Fatalf("named group missing: %v", err)
	}
}
