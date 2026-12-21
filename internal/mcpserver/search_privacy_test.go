package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestGroupOnlyPrivateAuthorAcrossSearchModes(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		f := newFixtureWithOptions(t, Options{EmbeddingsDisabled: disabled})
		ctx := context.Background()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(f.store.UpsertContact(ctx, "3344", "Nora"))
		must(f.store.UpsertChat(ctx, store.Chat{ID: "8888", Name: "Club", Kind: "group", LastActivity: testBase + 3*testMin}))
		_, err := f.store.SetContactTag(ctx, "3344", "private")
		must(err)
		must(f.store.UpsertMessages(ctx, []store.Message{
			{ChatID: "8888", ID: "open", SenderID: "5555", Text: "planificare publica", Kind: "text", TS: testBase},
			{ChatID: "8888", ID: "hidden", SenderID: "3344", Text: "planificare rezervata", Kind: "text", TS: testBase + testMin},
		}))
		for _, tc := range []struct{ name, query string }{{"search", `"planificare"`}, {"search", "planificare"}, {"search_messages", "planificare"}, {"semantic_search", "planificare"}} {
			for _, scope := range []string{"", "from", "chat_id"} {
				args := map[string]any{"query": tc.query}
				switch scope {
				case "from":
					args["from"] = "3344"
				case "chat_id":
					args["chat_id"] = "8888"
				default:
					args["limit"] = 1
				}
				r := call(t, f.session, tc.name, args)
				if tc.name == "search" {
					filtered := structured(t, r)["private_authors_filtered"] == true
					if filtered != (scope == "") {
						t.Errorf("privacy marker mismatch: disabled=%v scope=%q query=%q", disabled, scope, tc.query)
					}
				}
				text := resultText(t, r)
				if r.IsError || strings.Contains(text, "rezervata") != (scope != "") || scope == "" && !strings.Contains(text, "publica") {
					t.Errorf("%s disabled=%v scope=%q query=%q: %s", tc.name, disabled, scope, tc.query, text)
				}
			}
		}
	}
}

func TestDirectQuestionAndImmediateAnswer(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "771", Name: "Shop", Kind: "individual", LastActivity: testBase + testMin}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "771", ID: "request", SenderID: "me", FromMe: true, Text: "Care este codul dulapului de la recepție?", Kind: "text", TS: testBase},
		{ChatID: "771", ID: "answer", SenderID: "771", Text: "Maro 7230.", Kind: "text", TS: testBase + testMin},
	}); err != nil {
		t.Fatal(err)
	}
	for _, filter := range []string{"", "from", "exact", "before"} {
		args := map[string]any{"query": "Care este codul dulapului de la recepție?", "limit": 2}
		switch filter {
		case "from":
			args["from"] = "me"
		case "exact":
			args["match"] = "words"
			args["include_context"] = false
		case "before":
			args["until"] = time.UnixMilli(testBase + testMin).UTC().Format(time.RFC3339)
		}
		res := call(t, f.session, "search", args)
		if res.IsError || strings.Contains(resultText(t, res), "(id answer)") != (filter == "") {
			t.Errorf("filter=%s: %s", filter, resultText(t, res))
		}
	}
}

func TestPrivatePeersWithoutRosterAndMixedGroupPreviews(t *testing.T) {
	f := newFixtureWithOptions(t, Options{EmbeddingsDisabled: true})
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.store.UpsertContact(ctx, "fbp:3344", "Nora"))
	_, err := f.store.SetContactTag(ctx, "fbp:3344", "private")
	must(err)
	for _, c := range []store.Chat{
		{ID: "815", Name: "Imported", Kind: "individual"},
		{ID: "816", Name: "Linked", Kind: "individual", FBThreadKey: 3344},
		{ID: "fb:live:3344", Name: "Direct", Kind: "individual"},
		{ID: "8888", Name: "Club", Kind: "group"},
	} {
		must(f.store.UpsertChat(ctx, c))
	}
	now := time.Now().UnixMilli()
	must(f.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "815", ID: "q", SenderID: "fbp:3344", Text: "planificare secret-in", Kind: "text", TS: now - 5},
		{ChatID: "815", ID: "a", SenderID: "me", FromMe: true, Text: "planificare secret-out", Kind: "text", TS: now - 4},
		{ChatID: "816", ID: "b", SenderID: "me", FromMe: true, Text: "planificare secret-key", Kind: "text", TS: now - 3},
		{ChatID: "fb:live:3344", ID: "c", SenderID: "me", FromMe: true, Text: "planificare secret-live", Kind: "text", TS: now - 2},
		{ChatID: "8888", ID: "open", SenderID: "5555", Text: "planificare publica", Kind: "text", TS: now - 1},
		{ChatID: "8888", ID: "hidden", SenderID: "fbp:3344", Text: "planificare secret-group", Kind: "text", TS: now},
	}))
	for _, name := range []string{"search", "search_messages", "catch_up"} {
		args := map[string]any{}
		if name != "catch_up" {
			args["query"] = "planificare"
		}
		res := call(t, f.session, name, args)
		text := resultText(t, res)
		if res.IsError || strings.Contains(text, "secret-") || !strings.Contains(text, "publica") {
			t.Errorf("%s visibility: %s", name, text)
		}
		if name == "catch_up" && structured(t, res)["unread_messages"] != float64(1) {
			t.Error("count includes hidden messages")
		}
	}
	res := call(t, f.session, "search", map[string]any{"query": "planificare", "chat_id": "815"})
	if res.IsError || !strings.Contains(resultText(t, res), "secret-out") {
		t.Error("explicit selection failed")
	}
}
