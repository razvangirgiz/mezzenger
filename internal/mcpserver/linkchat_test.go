package mcpserver

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func seedLinkChatPair(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	for _, c := range []store.Contact{
		{ID: "p:me", Name: "Me"}, {ID: "p:ana", Name: "Ana Pop"}, {ID: "fbp:222", Name: "Ana Pop"},
	} {
		if err := st.UpsertContact(ctx, c.ID, c.Name); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:ana", Kind: "individual", Name: "Ana Pop", LastActivity: 100}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertParticipants(ctx, "fb:archive:ana", []store.Contact{{ID: "p:ana", Name: "Ana Pop"}, {ID: "p:me", Name: "Me"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{
		{ChatID: "fb:archive:ana", ID: "1000-ana", SenderID: "p:ana", TS: 1000, Text: "old", Kind: "text"},
		{ChatID: "fb:archive:ana", ID: "1001-me", SenderID: "p:me", FromMe: true, TS: 1001, Text: "answer", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana Pop", FBThreadKey: 222, LastActivity: 2000}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{
		{ChatID: "fb:live:222", ID: "7523414462639260033", SenderID: "fbp:222", TS: 2000, Text: "new", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLinkChatRequiresAndUsesOwnerApproval(t *testing.T) {
	for _, protocol := range []string{"2025-11-25", "2026-07-28"} {
		t.Run(protocol, func(t *testing.T) {
			var prompt string
			prompts := 0
			clientOpts := &mcp.ClientOptions{ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				prompts++
				prompt = req.Params.Message
				return &mcp.ElicitResult{Action: "accept"}, nil
			}}
			f := newFixtureWithClientOptions(t, Options{}, clientOpts, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
			seedLinkChatPair(t, f.store)
			res := call(t, f.session, "link_chat", map[string]any{"archive_chat_id": "fb:archive:ana", "live_chat_id": "fb:live:222"})
			if res.IsError || prompts != 1 {
				t.Fatalf("link_chat: prompts=%d %s", prompts, resultText(t, res))
			}
			if !strings.Contains(prompt, "Facebook id 222") || !strings.Contains(prompt, "not proof") {
				t.Fatalf("approval prompt omits the exact destination or warning:\n%s", prompt)
			}
			out := structured(t, res)
			if out["chat_id"] != "fb:archive:ana" || out["merged_chat_id"] != "fb:live:222" || number(t, out, "moved_messages") != 1 {
				t.Fatalf("structured result: %+v", out)
			}
			chat, err := f.store.Chat(context.Background(), "fb:archive:ana")
			if err != nil {
				t.Fatal(err)
			}
			if chat.FBThreadKey != 222 || !chat.LinkConfirmed {
				t.Fatalf("confirmed link: %+v", chat)
			}
			if _, err = f.store.Chat(context.Background(), "fb:live:222"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("live chat still exists: %v", err)
			}
			if got := f.store.CanonicalContactID("p:ana"); got != "fbp:222" {
				t.Fatalf("identity was not merged after confirmation: %q", got)
			}
		})
	}
}

func TestLinkChatDeclineLeavesBothConversations(t *testing.T) {
	prompts := 0
	clientOpts := &mcp.ClientOptions{ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		prompts++
		return &mcp.ElicitResult{Action: "decline"}, nil
	}}
	f := newFixtureWithClientOptions(t, Options{}, clientOpts, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	seedLinkChatPair(t, f.store)
	res := call(t, f.session, "link_chat", map[string]any{"archive_chat_id": "fb:archive:ana", "live_chat_id": "fb:live:222"})
	if !res.IsError || prompts != 1 || !strings.Contains(resultText(t, res), "not confirmed") {
		t.Fatalf("declined link: prompts=%d %s", prompts, resultText(t, res))
	}
	archive, err := f.store.Chat(context.Background(), "fb:archive:ana")
	if err != nil {
		t.Fatal(err)
	}
	if archive.FBThreadKey != 0 || archive.LinkConfirmed {
		t.Fatalf("declined link changed the archive: %+v", archive)
	}
	if _, err = f.store.Chat(context.Background(), "fb:live:222"); err != nil {
		t.Fatalf("declined link removed the live chat: %v", err)
	}
	if got := f.store.CanonicalContactID("p:ana"); got != "p:ana" {
		t.Fatalf("declined link merged an identity: %q", got)
	}
}

func TestMCPToolPicksUpTerminalIdentityMerge(t *testing.T) {
	f := newFixtureWithOptions(t, Options{})
	seedLinkChatPair(t, f.store)
	terminal, err := store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	if _, err = terminal.LinkChat(context.Background(), "fb:archive:ana", "fb:live:222"); err != nil {
		t.Fatal(err)
	}
	if got := f.store.CanonicalContactID("p:ana"); got != "p:ana" {
		t.Fatalf("test setup expected a stale alias cache, got %q", got)
	}

	res := call(t, f.session, "get_contact", map[string]any{"contact_id": "p:ana"})
	if res.IsError {
		t.Fatalf("contact after terminal merge: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["contact_id"] != "fbp:222" {
		t.Fatalf("contact resolved to %+v", out["contact_id"])
	}
	if got := f.store.CanonicalContactID("p:ana"); got != "fbp:222" {
		t.Fatalf("tool call did not refresh aliases: %q", got)
	}
}

func TestLinkChatWithoutClientApprovalPointsToTerminal(t *testing.T) {
	f := newFixtureWithOptions(t, Options{})
	seedLinkChatPair(t, f.store)
	res := call(t, f.session, "link_chat", map[string]any{"archive_chat_id": "fb:archive:ana", "live_chat_id": "fb:live:222"})
	if !res.IsError || !strings.Contains(resultText(t, res), "mezzenger link-chat") {
		t.Fatalf("no approval client: %s", resultText(t, res))
	}
	archive, err := f.store.Chat(context.Background(), "fb:archive:ana")
	if err != nil {
		t.Fatal(err)
	}
	if archive.FBThreadKey != 0 {
		t.Fatalf("unconfirmed link changed the archive: %+v", archive)
	}
}
