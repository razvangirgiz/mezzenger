package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestListGroupMembersRoster(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const id = "fb:live:group:900000000000001@g.us"
	if err := f.store.UpsertChat(ctx, store.Chat{
		ID: id, Kind: "group", Name: "Adopters", LiveJID: "900000000000001@g.us",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertContact(ctx, "fbp:222", "Ana Pop"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertContact(ctx, "fbp:333", "333"); err != nil {
		t.Fatal(err)
	}
	if memberLabel("fbp:333", "username") != "333" || memberLabel("fbp:333", "Ana Pop") != "Ana Pop" {
		t.Fatal("member label replaced a real name or kept username")
	}
	if err := f.store.ReplaceGroupMembers(ctx, id, []store.Contact{
		{ID: "fbp:222", Admin: true},
		{ID: "fbp:333"},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, f.session, "list_group_members", map[string]any{"chat_id": "900000000000001@g.us"})
	if res.IsError {
		t.Fatalf("by jid: %s", resultText(t, res))
	}
	body := structured(t, res)
	if body["source"] != "roster" || number(t, body, "count") != 2 || body["chat_id"] != id {
		t.Fatalf("structured: %#v", body)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "2 participants") || !strings.Contains(text, "Ana Pop  fbp:222  admin") {
		t.Fatalf("text:\n%s", text)
	}
	if strings.Contains(text, "username") || strings.Contains(text, "seen sender") {
		t.Fatalf("placeholder or fallback leaked:\n%s", text)
	}
	foundNumeric := false
	for _, item := range items(t, body, "members") {
		member := item.(map[string]any)
		if member["contact_id"] == "fbp:333" {
			foundNumeric = member["name"] == "333"
			if member["admin"] == true {
				t.Fatalf("non-admin flagged: %#v", member)
			}
		}
	}
	if !foundNumeric {
		t.Fatalf("numeric fallback missing: %#v", body["members"])
	}

	res = call(t, f.session, "list_group_members", map[string]any{"name": "adopters"})
	if res.IsError || resultText(t, res) != text {
		t.Fatalf("by name: %s", resultText(t, res))
	}
}

func TestListGroupMembersSeenSenders(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	res := call(t, f.session, "list_group_members", map[string]any{"chat_id": "200"})
	if res.IsError {
		t.Fatalf("seen: %s", resultText(t, res))
	}
	body := structured(t, res)
	if body["source"] != "seen" || number(t, body, "count") != 2 || body["name"] != "Transport" {
		t.Fatalf("structured: %#v", body)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "2 seen senders, not the full roster") || !strings.Contains(text, "Ana Pop") || !strings.Contains(text, "Mihai Ionescu") {
		t.Fatalf("text:\n%s", text)
	}
	if strings.Contains(text, "admin") {
		t.Fatalf("seen senders marked admin:\n%s", text)
	}
}

func TestListGroupMembersErrors(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "g1", Kind: "group", Name: "Family", LastActivity: 2}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "g2", Kind: "group", Name: "Family", LastActivity: 1}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "pass chat_id or name"},
		{map[string]any{"chat_id": "ana"}, "is not a group"},
		{map[string]any{"name": "nobody"}, "not found"},
		{map[string]any{"name": "Family"}, "Pass chat_id"},
		{map[string]any{"chat_id": "missing", "name": "Transport"}, "seen sender"},
	}
	for _, tc := range cases {
		res := call(t, f.session, "list_group_members", tc.args)
		text := resultText(t, res)
		if tc.want == "seen sender" {
			if res.IsError || !strings.Contains(text, tc.want) {
				t.Fatalf("%v: %s", tc.args, text)
			}
			continue
		}
		if !res.IsError || !strings.Contains(text, tc.want) {
			t.Fatalf("%v: %s", tc.args, text)
		}
	}
}

func TestListGroupMembersDoesNotRegisterSend(t *testing.T) {
	f := newFixture(t)
	for tool, err := range f.session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name == "send_message" {
			t.Fatal("send_message is registered without the opt-in")
		}
	}
}
