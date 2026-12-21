package store

import (
	"context"
	"testing"
)

func TestPlaceholderPersonNameCoversDashAndDigits(t *testing.T) {
	for _, name := range []string{"", " - ", "Unknown", "username", "12345", "500000001"} {
		if !PlaceholderPersonName(name, "500000001") {
			t.Fatalf("%q should be a placeholder for a person", name)
		}
	}
	for _, name := range []string{"Ana Pop", "Ana 2", "R2D2"} {
		if PlaceholderPersonName(name, "500000001") {
			t.Fatalf("%q is a real name", name)
		}
	}
	// A group may be titled with digits only.
	if PlaceholderGroupTitle("2024", "999") {
		t.Fatal("digits-only group title treated as placeholder")
	}
	if !PlaceholderGroupTitle("-", "999") {
		t.Fatal("dash group title should be a placeholder")
	}
}

func TestUpsertChatKeepsRealNameOverPlaceholder(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:7", Kind: "individual", Name: "Ana Pop", FBThreadKey: 7}))
	for _, placeholder := range []string{"username", "-", "12345", "7"} {
		must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:7", Kind: "individual", Name: placeholder, FBThreadKey: 7}))
	}
	if chat, err := s.Chat(ctx, "fb:live:7"); err != nil || chat.Name != "Ana Pop" {
		t.Fatalf("one-to-one name: %+v %v", chat, err)
	}
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:7", Kind: "individual", Name: "Ana Maria Pop", FBThreadKey: 7}))
	if chat, _ := s.Chat(ctx, "fb:live:7"); chat.Name != "Ana Maria Pop" {
		t.Fatalf("real rename was refused: %q", chat.Name)
	}

	group := Chat{ID: "fb:live:group:9@g.us", Kind: "group", Name: "Group trip Bali", LiveJID: "9@g.us"}
	must(t, s.UpsertChat(ctx, group))
	group.Name = "Group: Ana Pop"
	must(t, s.UpsertChat(ctx, group))
	if chat, _ := s.Chat(ctx, group.ID); chat.Name != "Group trip Bali" {
		t.Fatalf("generated name replaced a real title: %q", chat.Name)
	}
	group.Name = "2024"
	must(t, s.UpsertChat(ctx, group))
	if chat, _ := s.Chat(ctx, group.ID); chat.Name != "2024" {
		t.Fatalf("digits-only group title refused: %q", chat.Name)
	}
}

func TestPlaceholderLiveUserIDsFindsDashAndDigits(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:7", Kind: "individual", Name: "-", FBThreadKey: 7}))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:8", Kind: "individual", Name: "4242", FBThreadKey: 8}))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:9", Kind: "individual", Name: "Ana", FBThreadKey: 9}))
	ids, err := s.PlaceholderLiveUserIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]bool{}
	for _, id := range ids {
		got[id] = true
	}
	if !got[7] || !got[8] || got[9] {
		t.Fatalf("placeholder ids: %v", ids)
	}
}
