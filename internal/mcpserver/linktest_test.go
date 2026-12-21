package mcpserver

import (
	"context"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// confirmAnaLink puts the fixture's archive-shaped individual chat in the
// state produced by an owner-confirmed link_chat merge.
func confirmAnaLink(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	if chat, err := st.Chat(ctx, "ana"); err == nil && chat.FBThreadKey == 777 && chat.LinkConfirmed {
		return
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:777", Kind: "individual", Name: "Ana Pop", FBThreadKey: 777}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LinkChat(ctx, "ana", "fb:live:777"); err != nil {
		t.Fatal(err)
	}
}
