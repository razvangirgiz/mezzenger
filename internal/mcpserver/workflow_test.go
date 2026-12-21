package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestWorkInboxReadQuestionAndSavedSteps(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	for _, m := range []store.Message{
		{ChatID: "ana", ID: "question", SenderID: "ana", TS: now - 2*testMin, Kind: "text", Text: "Când pot veni?"},
		{ChatID: "ana", ID: "thanks", SenderID: "ana", TS: now - testMin, Kind: "text", Text: "Mulțumesc!"},
		{ChatID: "300", ID: "ack", SenderID: "300", TS: now - testMin, Kind: "text", Text: "Mulțumesc!"},
		{ChatID: "200", ID: "group-question", SenderID: "ana", TS: now - testMin, Kind: "text", Text: "Vine cineva?"},
	} {
		if err := f.store.UpsertMessages(ctx, []store.Message{m}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.MarkRead(ctx, "ana", now); err != nil {
		t.Fatal(err)
	}
	_, err := f.store.UpsertContactFact(ctx, store.FactInput{
		ContactID: "300", Kind: "next_step", Text: "Send the timetable", SourceChatID: "300", SourceMessageID: "ack",
	})
	if err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "work_inbox", nil)
	out := structured(t, res)
	replies := items(t, out, "reply_needed")
	if len(replies) != 1 || replies[0].(map[string]any)["chat_id"] != "ana" ||
		replies[0].(map[string]any)["message"].(map[string]any)["id"] != "question" {
		t.Fatalf("work inbox replies: %s", resultText(t, res))
	}
	steps := items(t, out, "open_next_steps")
	if len(steps) != 1 || steps[0].(map[string]any)["contact_id"] != "300" ||
		out["source"].(map[string]any)["live_state"] != "not configured" {
		t.Fatalf("work inbox steps or source: %s", resultText(t, res))
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "answer", SenderID: "me", FromMe: true, TS: now, Kind: "text", Text: "Mâine."},
	}); err != nil {
		t.Fatal(err)
	}
	out = structured(t, call(t, f.session, "work_inbox", nil))
	if len(items(t, out, "reply_needed")) != 0 || len(items(t, out, "open_next_steps")) != 1 {
		t.Fatalf("sending a reply should clear only that candidate: %+v", out)
	}
}

func TestFeedPollsLateMessagesAfterAnEmptyArchive(t *testing.T) {
	f := newFixture(t)
	res := call(t, f.session, "feed", nil)
	cursor := structured(t, res)["next_cursor"].(string)
	if cursor == "" || !strings.Contains(resultText(t, res), "local archive only") {
		t.Fatalf("empty feed needs a checkpoint and source: %s", resultText(t, res))
	}
	f.seed(t)
	res = call(t, f.session, "feed", map[string]any{"cursor": cursor})
	cursor = structured(t, res)["next_cursor"].(string)
	if err := f.store.UpsertMessages(context.Background(), []store.Message{
		{ChatID: "ana", ID: "late-1", SenderID: "ana", TS: testBase, Kind: "text", Text: "First late message"},
		{ChatID: "ana", ID: "late-2", SenderID: "ana", TS: testBase - testMin, Kind: "text", Text: "Second late message"},
	}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"late-1", "late-2"} {
		out := structured(t, call(t, f.session, "feed", map[string]any{"cursor": cursor, "limit": 1}))
		msgs := items(t, out, "messages")
		if len(msgs) != 1 || msgs[0].(map[string]any)["message_id"] != want || out["has_more"] != (i == 0) {
			t.Fatalf("unexpected late-message page: %+v", out)
		}
		cursor = out["next_cursor"].(string)
	}
}

func TestDraftApprovalThroughClientAndRevisionChange(t *testing.T) {
	cases := []struct{ protocol, action string }{
		{"2025-11-25", "accept"},
		{"2026-07-28", "accept"},
		{"2026-07-28", "decline"},
		{"2026-07-28", "edit during approval"},
	}
	for _, tc := range cases {
		t.Run(tc.protocol+"/"+tc.action, func(t *testing.T) {
			sender := &fakeLive{ready: true}
			var f *fixture
			var prompted bool
			f = newFixtureWithClientOptions(t, Options{AllowSend: true, Live: sender}, &mcp.ClientOptions{
				ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					prompted = true
					if !strings.Contains(req.Params.Message, `"Ana Pop"`) || !strings.Contains(req.Params.Message, `"salut"`) || !strings.Contains(req.Params.Message, "Facebook id 777") {
						return nil, fmt.Errorf("approval omitted recipient, destination or text: %q", req.Params.Message)
					}
					switch tc.action {
					case "decline":
						return &mcp.ElicitResult{Action: "decline"}, nil
					case "edit during approval":
						drafts, err := f.store.ListReplyDrafts(ctx, 1)
						if err != nil || len(drafts) != 1 {
							return nil, fmt.Errorf("read draft to edit: %v", err)
						}
						d := drafts[0]
						if _, err = f.store.SaveReplyDraft(ctx, d.ID, d.Revision, d.ChatID, "updated text"); err != nil {
							return nil, err
						}
					}
					return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, nil
				},
			}, &mcp.ClientSessionOptions{ProtocolVersion: tc.protocol})
			f.seed(t)
			confirmAnaLink(t, f.store)
			saved := call(t, f.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "salut"})
			d := structured(t, saved)
			args := map[string]any{"draft_id": d["draft_id"], "revision": d["revision"]}
			res := call(t, f.session, "send_message", args)
			wantCalls := 0
			if tc.action == "accept" {
				wantCalls = 1
			}
			if !prompted || res.IsError != (tc.action != "accept") || sender.sendCalls != wantCalls {
				t.Fatalf("approval %q: sent %d times; %s", tc.action, sender.sendCalls, resultText(t, res))
			}
			if tc.action == "edit during approval" && !strings.Contains(resultText(t, res), store.ErrDraftChanged.Error()) {
				t.Fatalf("expected stale approval to fail: %s", resultText(t, res))
			}
		})
	}
}

func TestDraftFailureBeforeAttemptCanBeRetried(t *testing.T) {
	sender := &fakeLive{ready: true, err: fmt.Errorf("%w: socket closed", store.ErrReplyNotSent)}
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: sender})
	f.seed(t)
	args := draftArgs(t, f, true)
	res := call(t, f.session, "send_message", args)
	if !res.IsError || !strings.Contains(resultText(t, res), "draft is saved") {
		t.Fatalf("preflight failure: %s", resultText(t, res))
	}
	draft, err := f.store.ReplyDraft(context.Background(), args["draft_id"].(int64))
	if err != nil || draft.State != store.DraftApproved {
		t.Fatalf("saved state: %s, %v", draft.State, err)
	}
	sender.err = errors.New("lost acknowledgment")
	res = call(t, f.session, "send_message", args)
	if !res.IsError || !strings.Contains(resultText(t, res), "uncertain") {
		t.Fatalf("ambiguous outcome: %s", resultText(t, res))
	}
	sender.err = nil
	res = call(t, f.session, "send_message", args)
	if !res.IsError || sender.sendCalls != 2 {
		t.Fatalf("an uncertain draft was retried: %s", resultText(t, res))
	}
}
