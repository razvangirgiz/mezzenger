package mcpserver

import (
	"context"
	"fmt"
	"reflect"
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
	calls  []receiptCall
	failOn int
}

func (s *receiptSender) Ready() bool { return true }

func (s *receiptSender) SendText(context.Context, string, string) (string, error) {
	return "", fmt.Errorf("unexpected message send")
}

func (s *receiptSender) MarkRead(_ context.Context, ids []string, until int64, chat, sender string) error {
	s.calls = append(s.calls, receiptCall{slices.Clone(ids), until, chat, sender})
	if len(s.calls) == s.failOn {
		return fmt.Errorf("receipt rejected")
	}
	return nil
}

func TestMarkReadReportsOnlySentReceipts(t *testing.T) {
	const chat = "fb:live:222"
	const incoming = "7600000000000000001"
	cases := []struct {
		name     string
		messages []store.Message
		wantSent bool
	}{
		{
			name: "only outgoing message",
			messages: []store.Message{
				{ChatID: chat, ID: "7600000000000000002", FromMe: true, TS: 1000, Text: "salut", Kind: "text"},
			},
		},
		{
			name: "only system and unsent messages",
			messages: []store.Message{
				{ChatID: chat, ID: "7600000000000000003", SenderID: "fbp:222", TS: 1000, Kind: "system"},
				{ChatID: chat, ID: "7600000000000000004", SenderID: "fbp:222", TS: 2000, Kind: "unsent"},
			},
		},
		{
			name: "only local and inbox ids",
			messages: []store.Message{
				{ChatID: chat, ID: "1000-ana", SenderID: "fbp:222", TS: 1000, Kind: "text"},
				{ChatID: chat, ID: "mid.$example", SenderID: "fbp:222", TS: 2000, Kind: "text"},
			},
		},
		{
			name: "incoming message",
			messages: []store.Message{
				{ChatID: chat, ID: incoming, SenderID: "fbp:222", TS: 1000, Text: "salut", Kind: "text"},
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
				if len(sender.calls) != 1 || !slices.Equal(sender.calls[0].ids, []string{incoming}) {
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

func TestMarkReadGroupReceipts(t *testing.T) {
	ctx := context.Background()
	const chat = "fb:archive:team"
	const group = "fb:live:group:999@g.us"
	const a, b, c = "7600000000000000001", "7600000000000000002", "7600000000000000003"
	want := []receiptCall{
		{[]string{c, a}, 4000, "999@g.us", "333@msgr"},
		{[]string{b}, 4000, "999@g.us", "444@msgr"},
	}
	for _, tc := range []struct {
		name          string
		failOn, calls int
		sent          bool
		text          string
	}{
		{"two authors", 0, 2, true, "Read receipt sent."},
		{"first fails", 1, 1, false, "Local only"},
		{"second fails", 2, 2, true, "Some read receipts sent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot := &LiveSlot{}
			f := newFixtureWithOptions(t, Options{Live: slot})
			sender := &receiptSender{failOn: tc.failOn}
			slot.Set(live.NewSyncer(ctx, f.store, 111, "Me", sender, nil, zerolog.Nop()))
			if err := f.store.UpsertChat(ctx, store.Chat{ID: group, Kind: "group", LiveJID: "999@g.us", Encrypted: true}); err != nil {
				t.Fatal(err)
			}
			if err := f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "group"}); err != nil {
				t.Fatal(err)
			}
			if err := f.store.UpsertMessages(ctx, []store.Message{
				{ChatID: group, ID: a, SenderID: "fbp:333", TS: 1000, Kind: "text"},
				{ChatID: group, ID: b, SenderID: "fbp:444", TS: 2000, Kind: "text"},
				{ChatID: group, ID: c, SenderID: "fbp:333", TS: 3000, Kind: "media"},
				{ChatID: chat, ID: "4000-ana", SenderID: "p:ana", TS: 4000, Kind: "text"},
				{ChatID: group, ID: "7600000000000000004", SenderID: "fbp:555", TS: 5000, Kind: "text"},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.LinkChat(ctx, chat, group); err != nil {
				t.Fatal(err)
			}
			res := call(t, f.session, "mark_read", map[string]any{"chat_id": chat, "up_to": "1970-01-01T00:00:04Z"})
			if !reflect.DeepEqual(sender.calls, want[:tc.calls]) {
				t.Fatalf("receipt calls: %+v, want %+v", sender.calls, want[:tc.calls])
			}
			out, text := structured(t, res), resultText(t, res)
			if res.IsError || out["receipt_sent"] != tc.sent || !strings.Contains(text, tc.text) || number(t, out, "up_to_ms") != 4000 || number(t, out, "unread") != 1 {
				t.Fatalf("mark_read: %#v, %s", out, text)
			}
			if (out["receipt_error"] != nil) != (tc.failOn != 0) || strings.Contains(text, "receipt rejected") != (tc.failOn != 0) || (out["receipt_up_to_ms"] != nil) != tc.sent {
				t.Fatalf("receipt status: %#v, %s", out, text)
			}
		})
	}
}

func TestMarkReadLimitsWholeGroup(t *testing.T) {
	ctx := context.Background()
	const chat = "fb:live:group:999@g.us"
	slot := &LiveSlot{}
	f := newFixtureWithOptions(t, Options{Live: slot, CompactOutput: true})
	sender := &receiptSender{}
	slot.Set(live.NewSyncer(ctx, f.store, 111, "Me", sender, nil, zerolog.Nop()))
	if err := f.store.UpsertChat(ctx, store.Chat{ID: chat, Kind: "group", LiveJID: "999@g.us"}); err != nil {
		t.Fatal(err)
	}
	var messages []store.Message
	for i := 1; i <= 102; i++ {
		messages = append(messages, store.Message{ChatID: chat, ID: fmt.Sprintf("7600000000000000%03d", i),
			SenderID: fmt.Sprintf("fbp:%d", 222+i%2), TS: int64(i) * 1000, Kind: "text"})
	}
	if err := f.store.UpsertMessages(ctx, messages); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "mark_read", map[string]any{"chat_id": chat})
	if res.IsError || res.StructuredContent != nil || len(sender.calls) != 2 || !strings.Contains(resultText(t, res), "Read receipt sent.") {
		t.Fatalf("group calls: %+v, %s", sender.calls, resultText(t, res))
	}
	for i, batch := range sender.calls {
		if batch.sender != fmt.Sprintf("%d@msgr", 222+i) || len(batch.ids) != 50 {
			t.Fatalf("unexpected batch: %+v", batch)
		}
		for j, id := range batch.ids {
			if want := messages[len(messages)-1-i-2*j].ID; id != want {
				t.Fatalf("sender %s: got %s, want %s", batch.sender, id, want)
			}
		}
	}
}
