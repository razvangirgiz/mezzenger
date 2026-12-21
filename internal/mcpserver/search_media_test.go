package mcpserver

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestSearchBatchedMediaParity(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	msgs := []store.Message{
		{ChatID: "ana", ID: "album", TS: testBase + 40*testMin, Text: "batchmedia album", Kind: "media"},
		{ChatID: "ana", ID: "missing", TS: testBase + 30*testMin, Text: "batchmedia missing", Kind: "media"},
		{ChatID: "other", ID: "album", TS: testBase + 20*testMin, Text: "batchmedia other", Kind: "media"},
		{ChatID: "ana", ID: "plain", TS: testBase + 10*testMin, Text: "batchmedia plain", Kind: "text"},
	}
	if err := f.store.UpsertMessages(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	for _, a := range []store.Attachment{
		{ChatID: "ana", MessageID: "album", Ordinal: 0, Path: "/missing/a.jpg", Mime: "image/jpeg", Kind: "image"},
		{ChatID: "ana", MessageID: "album", Ordinal: 1, Path: "/missing/b.jpg", Mime: "image/jpeg", Kind: "image"},
		{ChatID: "other", MessageID: "album", Path: "/missing/c.pdf", Mime: "application/pdf", Kind: "file"},
	} {
		if err := f.store.UpsertAttachment(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	s := &server{store: f.store, loc: time.UTC}
	_, out, err := s.searchMessages(ctx, nil, searchMessagesInput{Query: "batchmedia"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Matches) != len(msgs) {
		t.Fatalf("matches: %+v", out.Matches)
	}
	for i, m := range msgs {
		want := s.withMedia(ctx, s.snippetView(m, nil, searchRunes))
		want.Intent = out.Matches[i].Message.Intent
		if !reflect.DeepEqual(out.Matches[i].Message, want) {
			t.Fatalf("hit %d: got %+v, want %+v", i, out.Matches[i].Message, want)
		}
	}
	_, empty, err := s.searchMessages(ctx, nil, searchMessagesInput{Query: "unmatchedword"})
	if err != nil || len(empty.Matches) != 0 {
		t.Fatalf("empty: %+v, %v", empty, err)
	}
	if _, _, err := s.searchMessages(ctx, nil, searchMessagesInput{}); err == nil {
		t.Fatal("empty query accepted")
	}
}
