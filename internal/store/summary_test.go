package store

import (
	"context"
	"errors"
	"testing"
)

func TestSummarizeChat(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", Name: "Ana Pop"}))
	must(t, s.UpsertContact(ctx, "ana", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "quiet", "Quiet Person"))
	must(t, s.UpsertParticipants(ctx, "ana", []Contact{
		{ID: "ana", Name: "Ana Pop"},
		{ID: "quiet", Name: "Quiet Person"},
	}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ana", ID: "m1", SenderID: "ana", TS: 100, Text: "first", Kind: "text"},
		{ChatID: "ana", ID: "m2", SenderID: "me", FromMe: true, TS: 200, Text: "second", Kind: "text"},
		{ChatID: "ana", ID: "m3", SenderID: "ana", TS: 300, Text: "third", Kind: "text"},
		{ChatID: "other", ID: "x", SenderID: "ana", TS: 400, Text: "elsewhere", Kind: "text"},
	}))

	got, err := s.SummarizeChat(ctx, SummaryQuery{ChatID: "ana", Limit: 2})
	must(t, err)
	if got.MessageCount != 3 || got.FromMe != 1 || got.FromOthers != 2 {
		t.Fatalf("counts: %+v", got)
	}
	if got.OldestTS != 100 || got.NewestTS != 300 {
		t.Fatalf("range: %d %d", got.OldestTS, got.NewestTS)
	}
	if len(got.Recent) != 2 || got.Recent[0].ID != "m2" || got.Recent[1].ID != "m3" {
		t.Fatalf("recent: %+v", got.Recent)
	}
	if len(got.Participants) != 3 {
		t.Fatalf("participants: %+v", got.Participants)
	}
	if got.Participants[0].ID != "ana" || got.Participants[0].Messages != 2 || got.Participants[0].Name != "Ana Pop" {
		t.Fatalf("top participant: %+v", got.Participants[0])
	}
	if got.Participants[1].ID != "me" || !got.Participants[1].FromMe || got.Participants[1].Messages != 1 {
		t.Fatalf("self: %+v", got.Participants[1])
	}
	if got.Participants[2].ID != "quiet" || got.Participants[2].Messages != 0 || got.Participants[2].Name != "Quiet Person" {
		t.Fatalf("quiet participant: %+v", got.Participants[2])
	}
	if len(got.Intents) != 1 || got.Intents[0].Intent != "other" || got.Intents[0].Messages != 3 {
		t.Fatalf("intents: %+v", got.Intents)
	}

	window, err := s.SummarizeChat(ctx, SummaryQuery{ChatID: "ana", Since: 250, Limit: 10})
	must(t, err)
	if window.MessageCount != 1 || window.Recent[0].ID != "m3" || len(window.Participants) != 2 {
		t.Fatalf("window: count=%d recent=%+v participants=%+v", window.MessageCount, window.Recent, window.Participants)
	}

	if _, err = s.SummarizeChat(ctx, SummaryQuery{ChatID: "missing", Limit: 5}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing chat: %v", err)
	}
}
