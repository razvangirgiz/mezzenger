package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestMediaShownInReadMessagesAndContact(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "p1", SenderID: "ana", TS: testBase + 16*testMin, Kind: "media"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAttachment(ctx, store.Attachment{
		ChatID: "ana", MessageID: "p1", Path: "/data/media/dog.jpg", Mime: "image/jpeg",
		Filename: "dog.jpg", Size: 2048, Kind: "image", Width: 640, Height: 480,
	}); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "ana"})
	text := resultText(t, res)
	for _, want := range []string{"image/jpeg", "640x480", "dog.jpg"} {
		if !strings.Contains(text, want) {
			t.Fatalf("read_messages text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "[media]") {
		t.Fatalf("bare [media] placeholder left:\n%s", text)
	}
	out := structured(t, res)
	found := false
	for _, raw := range out["messages"].([]any) {
		m := raw.(map[string]any)
		if m["id"] != "p1" {
			continue
		}
		atts, _ := m["attachments"].([]any)
		if len(atts) != 1 {
			t.Fatalf("attachments: %#v", m)
		}
		a := atts[0].(map[string]any)
		if a["path"] != "/data/media/dog.jpg" || a["width"] != float64(640) {
			t.Fatalf("attachment: %#v", a)
		}
		found = true
	}
	if !found {
		t.Fatal("p1 missing from read_messages")
	}

	contact := resultText(t, call(t, f.session, "get_contact", map[string]any{"contact_id": "ana"}))
	if !strings.Contains(contact, "image/jpeg") {
		t.Fatalf("get_contact recent lacks media label:\n%s", contact)
	}
}

func TestMediaWithoutFileSaysSo(t *testing.T) {
	label := mediaLabel(messageRef{Kind: "media", MediaNote: noFileNote("1761000000000-ana")})
	if !strings.Contains(label, "archive") {
		t.Fatalf("label %q", label)
	}
}

func TestFactProposalTools(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	ctx := context.Background()
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: "q1", SenderID: "ana", TS: testBase + 20*testMin, Text: "Cățelul mai e disponibil pentru adopție?", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "propose_contact_facts", map[string]any{"contact_id": "ana"})
	if res.IsError {
		t.Fatalf("propose: %s", resultText(t, res))
	}
	list := structured(t, call(t, f.session, "list_fact_proposals", map[string]any{"contact_id": "ana"}))
	props, _ := list["proposals"].([]any)
	var id float64
	for _, raw := range props {
		p := raw.(map[string]any)
		if p["kind"] == "asked_about" && p["source_message_id"] == "q1" {
			id = p["id"].(float64)
		}
	}
	if id == 0 {
		t.Fatalf("no asked_about proposal: %#v", props)
	}
	contact := resultText(t, call(t, f.session, "get_contact", map[string]any{"contact_id": "ana"}))
	if !strings.Contains(contact, "proposed facts") {
		t.Fatalf("get_contact lacks pending proposals:\n%s", contact)
	}
	acc := structured(t, call(t, f.session, "accept_fact_proposal", map[string]any{"id": id}))
	accepted := acc["proposals"].([]any)[0].(map[string]any)
	if accepted["status"] != "accepted" || accepted["fact_id"] == nil {
		t.Fatalf("accept: %#v", accepted)
	}
	res = call(t, f.session, "reject_fact_proposal", map[string]any{"id": 999999})
	if !res.IsError {
		t.Fatal("rejecting a missing proposal should fail")
	}
}
