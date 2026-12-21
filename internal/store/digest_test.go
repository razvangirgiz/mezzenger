package store

import (
	"context"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

func TestDigestOrdersEveryChat(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "old", Kind: "individual", Name: "Old", LastActivity: 10, LastRead: 10}))
	must(t, s.UpsertChat(ctx, Chat{ID: "new", Kind: "individual", Name: "New", LastActivity: 30, LastRead: 0}))
	must(t, s.UpsertChat(ctx, Chat{ID: "mid", Kind: "group", Name: "Mid", LastActivity: 20, LastRead: 20}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "old", ID: "1", SenderID: "a", TS: 10, Text: "already read", Kind: "text"},
		{ChatID: "mid", ID: "1", SenderID: "b", TS: 20, Text: "group note", Kind: "text"},
		{ChatID: "new", ID: "1", SenderID: "c", TS: 30, Text: "How much is the fee?", Kind: "text"},
	}))

	got, err := s.Digest(ctx, 10)
	must(t, err)
	if len(got) != 3 || got[0].ID != "new" || got[1].ID != "mid" || got[2].ID != "old" {
		t.Fatalf("order: %+v", got)
	}
	if got[0].UnreadMessages != 1 || got[0].Latest == nil || got[0].Latest.Text != "How much is the fee?" || got[0].Latest.Intent != intent.Price {
		t.Fatalf("newest: %+v", got[0])
	}
	if got[2].UnreadMessages != 0 || got[2].Latest.Text != "already read" {
		t.Fatalf("read chat: %+v", got[2])
	}

	page, err := s.Digest(ctx, 1)
	must(t, err)
	if len(page) != 1 || page[0].ID != "new" {
		t.Fatalf("limit: %+v", page)
	}
}

func TestDigestLatestTieBreaksOnID(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "c", Kind: "individual", Name: "Ana", LastActivity: 10}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "c", ID: "a", SenderID: "ana", TS: 10, Text: "earlier id", Kind: "text"},
		{ChatID: "c", ID: "b", SenderID: "ana", TS: 10, Text: "later id", Kind: "text"},
	}))
	labels, err := s.SetChatLabel(ctx, "c", "adopters")
	must(t, err)
	if strings.Join(labels, ",") != "adopters" {
		t.Fatalf("set label: %v", labels)
	}
	got, err := s.Digest(ctx, 5)
	must(t, err)
	if len(got) != 1 || got[0].Latest == nil || got[0].Latest.ID != "b" || got[0].Latest.Text != "later id" {
		t.Fatalf("tie: %+v", got)
	}
	if len(got[0].Labels) != 1 || got[0].Labels[0] != "adopters" {
		t.Fatalf("labels: %+v", got[0].Labels)
	}
}
