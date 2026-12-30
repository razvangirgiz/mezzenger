package mcpserver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

type receiptCall struct {
	ids          []string
	until        int64
	chat, sender string
}

type receiptSender struct {
	calls []receiptCall
}

func (s *receiptSender) Ready() bool { return true }

func (s *receiptSender) SendText(context.Context, string, string) (string, error) {
	return "", fmt.Errorf("unexpected message send")
}

func (s *receiptSender) MarkRead(_ context.Context, ids []string, until int64, chat, sender string) error {
	s.calls = append(s.calls, receiptCall{slices.Clone(ids), until, chat, sender})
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
				if len(sender.calls) != 1 || !slices.Equal(sender.calls[0].ids, []string{"in"}) {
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

func TestMarkReadKeepsReceiptWithinRequest(t *testing.T) {
	ctx := context.Background()
	const chat = "fb:live:222"
	ten := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	eleven := ten.Add(time.Hour)
	slot := &LiveSlot{}
	f := newFixtureWithOptions(t, Options{Live: slot})
	if err := f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: chat, ID: "7600000000000000001", SenderID: "fbp:222", TS: ten.UnixMilli(), Kind: "text"},
		{ChatID: chat, ID: "7600000000000000002", SenderID: "fbp:222", TS: eleven.UnixMilli(), Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	// Reading offline must never expand a later, more limited live request.
	offline := call(t, f.session, "mark_read", map[string]any{"chat_id": chat})
	if got := structured(t, offline); got["receipt_sent"] != false || number(t, got, "up_to_ms") != float64(eleven.UnixMilli()) {
		t.Fatalf("offline mark: %#v", got)
	}
	sender := &receiptSender{}
	slot.Set(live.NewSyncer(ctx, f.store, 111, "Me", sender, nil, zerolog.Nop()))
	for _, tc := range []struct {
		name   string
		cutoff time.Time
		want   []string
	}{
		{"before epoch", time.Unix(-1, 0), nil},
		{"epoch", time.Unix(0, 0), nil},
		{"before first message", ten.Add(-time.Millisecond), nil},
		{"inclusive", ten, []string{"7600000000000000001"}},
		{"milliseconds", ten.Add(123 * time.Millisecond), []string{"7600000000000000001"}},
		{"future", eleven.Add(time.Hour), []string{"7600000000000000002", "7600000000000000001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender.calls = nil
			res := call(t, f.session, "mark_read", map[string]any{"chat_id": chat, "up_to": tc.cutoff.UTC().Format(time.RFC3339Nano)})
			out := structured(t, res)
			saved, err := f.store.Chat(ctx, chat)
			if err != nil || saved.LastRead != eleven.UnixMilli() || number(t, out, "up_to_ms") != float64(eleven.UnixMilli()) || number(t, out, "unread") != 0 {
				t.Fatalf("local read point: %+v, %v, %#v", saved, err, out)
			}
			if len(tc.want) == 0 {
				if len(sender.calls) != 0 || out["receipt_sent"] != false || out["receipt_up_to_ms"] != nil {
					t.Fatalf("unexpected receipt: %+v, %#v", sender.calls, out)
				}
				return
			}
			wantTime := min(tc.cutoff.UnixMilli(), eleven.UnixMilli())
			if len(sender.calls) != 1 || sender.calls[0].until != wantTime || !slices.Equal(sender.calls[0].ids, tc.want) {
				t.Fatalf("receipt calls: %+v", sender.calls)
			}
			limit := time.UnixMilli(wantTime).UTC().Format(time.RFC3339Nano)
			if out["receipt_sent"] != true || number(t, out, "receipt_up_to_ms") != float64(wantTime) || out["receipt_up_to"] != limit || !strings.Contains(resultText(t, res), limit) {
				t.Fatalf("receipt limit missing: %#v, %s", out, resultText(t, res))
			}
		})
	}
}
