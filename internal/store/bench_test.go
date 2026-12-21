package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/embed"
)

func benchStore(b *testing.B, chats, perChat int) *Store {
	b.Helper()
	s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	for c := 0; c < chats; c++ {
		chatID := fmt.Sprintf("chat-%04d", c)
		last := base + int64(c*perChat+perChat)*1000
		if err := s.UpsertChat(ctx, Chat{ID: chatID, Kind: "individual", LastActivity: last}); err != nil {
			b.Fatal(err)
		}
		batch := make([]Message, 0, 500)
		for i := 0; i < perChat; i++ {
			text := "raport despre proiect si factura lunara pentru echipa"
			if c == 0 && i == 0 {
				text += " unic"
			}
			batch = append(batch, Message{
				ChatID:   chatID,
				ID:       fmt.Sprintf("m-%d-%d", c, i),
				SenderID: fmt.Sprintf("person-%d", i%7),
				TS:       base + int64(c*perChat+i)*1000,
				Text:     text,
				Kind:     "text",
			})
			if len(batch) == cap(batch) {
				if err := s.UpsertMessages(ctx, batch); err != nil {
					b.Fatal(err)
				}
				batch = batch[:0]
			}
		}
		if err := s.UpsertMessages(ctx, batch); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	return s
}

func BenchmarkSearch(b *testing.B) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		query SearchQuery
		want  int
	}{
		{"Common", SearchQuery{Text: "factura", Limit: 20}, 20},
		{"InChat", SearchQuery{Text: "factura", ChatID: "chat-0199", Limit: 20}, 20},
		{"Rare", SearchQuery{Text: "unic", Limit: 20}, 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s := benchStore(b, 200, 100)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				got, err := s.Search(ctx, tc.query)
				if err != nil || len(got) != tc.want {
					b.Fatalf("search: got %d, want %d (%v)", len(got), tc.want, err)
				}
			}
		})
	}
}

func BenchmarkSemanticSearch(b *testing.B) {
	const chats, perChat = 100, 1000
	s, err := Open(filepath.Join(b.TempDir(), "semantic.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	topics := []string{"factura", "contract", "sedinta", "proiect", "raport", "transport", "livrare"}
	for c := range chats {
		batch := make([]Message, perChat)
		for i := range batch {
			n := c*perChat + i
			batch[i] = Message{
				ChatID: fmt.Sprintf("chat-%03d", c), ID: fmt.Sprintf("m-%06d", n),
				SenderID: fmt.Sprintf("sender-%d", n%8),
				TS:       int64(n + 1), Kind: "text",
				Text: fmt.Sprintf("echipa a discutat despre %s ieri, %s %d", topics[n%len(topics)], topics[n/len(topics)%len(topics)], n),
			}
		}
		if err := s.UpsertMessages(ctx, batch); err != nil {
			b.Fatal(err)
		}
	}
	model := embed.Hash()
	query := SemanticQuery{Text: "echipa a discutat despre proiect", Limit: 20, MinScore: 0.05}
	if got, err := s.SemanticSearch(ctx, model, query); err != nil || got.Indexed != chats*perChat || got.Pending != 0 {
		b.Fatalf("warm up index: indexed=%d pending=%d err=%v", got.Indexed, got.Pending, err)
	}
	for _, tc := range []struct{ name, chatID, senderID string }{
		{"Global", "", ""},
		{"Chat", "chat-099", ""},
		{"Sender", "", "sender-2"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			q := query
			q.ChatID, q.SenderID = tc.chatID, tc.senderID
			b.ReportAllocs()
			for b.Loop() {
				got, err := s.SemanticSearch(ctx, model, q)
				if err != nil || len(got.Matches) != q.Limit {
					b.Fatalf("search: got %d, want %d (%v)", len(got.Matches), q.Limit, err)
				}
			}
		})
	}
}

func BenchmarkUnreadChats(b *testing.B) {
	s := benchStore(b, 200, 100)
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := s.UnreadChats(ctx, 20); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkListChats(b *testing.B) {
	s := benchStore(b, 200, 100)
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := s.ListChats(ctx, "all", "", ChatCursor{}, 20); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFeedIdle(b *testing.B) {
	const perChat = 100
	for _, chats := range []int{200, 1000} {
		b.Run(fmt.Sprintf("%d_messages", chats*perChat), func(b *testing.B) {
			s := benchStore(b, chats, perChat)
			ctx := context.Background()
			latest, err := s.Feed(ctx, FeedCursor{}, "", 1)
			if err != nil {
				b.Fatal(err)
			}
			if len(latest.Messages) != 1 || latest.Messages[0].Intent == "" {
				b.Fatal("fixture needs a newest message with an intent")
			}
			last := latest.Messages[0]
			cursor := FeedCursor{Arrival: &latest.Checkpoint}
			for _, tc := range []struct{ name, intent string }{
				{"all", ""},
				{"with_intent", last.Intent},
			} {
				b.Run(tc.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						msgs, err := s.Feed(ctx, cursor, tc.intent, 20)
						if err != nil || len(msgs.Messages) != 0 {
							b.Fatalf("idle feed returned %d messages, err = %v", len(msgs.Messages), err)
						}
					}
				})
			}
		})
	}
}
