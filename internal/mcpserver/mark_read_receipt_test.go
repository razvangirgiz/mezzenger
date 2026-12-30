package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

type receiptSender struct {
	calls [][]string
}

func (s *receiptSender) Ready() bool { return true }

func (s *receiptSender) SendText(context.Context, string, string) (string, error) {
	return "", fmt.Errorf("unexpected message send")
}

func (s *receiptSender) MarkRead(_ context.Context, ids []string, _ int64, _, _ string) error {
	s.calls = append(s.calls, append([]string(nil), ids...))
	return nil
}

func TestMarkReadReportsOnlySentReceipts(t *testing.T) {
	const chat = "fb:live:222"
	cases := []struct {
		name     string
		messages []store.Message
		wantSent bool
	}{
		{
			name: "only outgoing message",
			messages: []store.Message{
				{ChatID: chat, ID: "out", FromMe: true, TS: 1000, Text: "salut", Kind: "text"},
			},
		},
		{
			name: "only system and unsent messages",
			messages: []store.Message{
				{ChatID: chat, ID: "system", SenderID: "fbp:222", TS: 1000, Kind: "system"},
				{ChatID: chat, ID: "unsent", SenderID: "fbp:222", TS: 2000, Kind: "unsent"},
			},
		},
		{
			name: "incoming message",
			messages: []store.Message{
				{ChatID: chat, ID: "in", SenderID: "fbp:222", TS: 1000, Text: "salut", Kind: "text"},
			},
			wantSent: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			slot := &LiveSlot{}
			f := newFixtureWithOptions(t, Options{Live: slot})
			sender := &receiptSender{}
			slot.Set(live.NewSyncer(ctx, f.store, 111, "Me", sender, nil, zerolog.Nop()))
			if err := f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
				t.Fatal(err)
			}
			if err := f.store.UpsertMessages(ctx, tc.messages); err != nil {
				t.Fatal(err)
			}

			res := call(t, f.session, "mark_read", map[string]any{"chat_id": chat})
			if res.IsError {
				t.Fatalf("mark_read: %s", resultText(t, res))
			}
			out := structured(t, res)
			if out["receipt_sent"] != tc.wantSent {
				t.Fatalf("receipt_sent: %#v", out)
			}
			if e, ok := out["receipt_error"]; ok && e != "" {
				t.Fatalf("unexpected receipt error: %#v", out)
			}
			text := resultText(t, res)
			if strings.Contains(text, "Read receipt sent.") != tc.wantSent {
				t.Fatalf("mark_read text: %s", text)
			}
			if tc.wantSent {
				if len(sender.calls) != 1 || len(sender.calls[0]) != 1 || sender.calls[0][0] != "in" {
					t.Fatalf("receipt calls: %#v", sender.calls)
				}
			} else {
				if len(sender.calls) != 0 {
					t.Fatalf("unexpected receipt calls: %#v", sender.calls)
				}
				if !strings.Contains(text, "Read receipt not sent: no incoming messages to acknowledge.") {
					t.Fatalf("mark_read text: %s", text)
				}
			}
			got, err := f.store.Chat(ctx, chat)
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.messages[len(tc.messages)-1].TS; got.LastRead != want {
				t.Fatalf("local last read = %d, want %d", got.LastRead, want)
			}
		})
	}
}
