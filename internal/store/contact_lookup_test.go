package store

import (
	"context"
	"slices"
	"testing"
)

func TestContactSearchRejectsConflictingPeers(t *testing.T) {
	s, ctx := open(t), context.Background()
	for person, name := range map[string]string{"fbp:701": "Dana East", "fbp:702": "Dana West"} {
		must(t, s.UpsertContact(ctx, person, name))
	}
	for _, chat := range []string{"fb:live:701", "archive", "contradiction"} {
		must(t, s.UpsertChat(ctx, Chat{ID: chat, Kind: "individual", Name: "Dana East", LastActivity: 10}))
		must(t, s.UpsertMessages(ctx, []Message{
			{ChatID: chat, ID: "first", SenderID: "fbp:701", TS: 1, Text: "garden", Kind: "text"},
		}))
	}
	for _, chat := range []string{"archive", "contradiction"} {
		must(t, s.UpsertMessages(ctx, []Message{
			{ChatID: chat, ID: "second", SenderID: "fbp:702", TS: 2, Text: "garden", Kind: "text"},
		}))
	}
	must(t, s.UpsertParticipants(ctx, "contradiction", []Contact{{ID: "fbp:701"}}))
	for _, chat := range []string{"fb:live:701", "archive", "contradiction"} {
		got, err := s.ExpandSearchChats(ctx, []string{chat})
		must(t, err)
		if !slices.Equal(got, []string{chat}) {
			t.Errorf("%s expanded through an ambiguous sender: %v", chat, got)
		}
	}
}
func TestContactRelationshipMentionsRequireBinding(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "fbp:731", "Camille Mica"))
	must(t, s.UpsertChat(ctx, Chat{ID: "fb:live:731", Kind: "individual", Name: "Camille Mica", LastActivity: 25}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "fb:live:731", ID: "named", SenderID: "fbp:731", TS: 1, Text: "Mon mari s’appelle Félix.", Kind: "text"},
		{ChatID: "fb:live:731", ID: "request", SenderID: "fbp:731", TS: 2, Text: "Ask my husband to call back.", Kind: "text"},
		{ChatID: "fb:live:731", ID: "query", SenderID: "fbp:731", TS: 3, Text: "Is Hugo my husband?", Kind: "text"},
		{ChatID: "fb:live:731", ID: "negative", SenderID: "fbp:731", TS: 4, Text: "Hugo nu este soțul meu.", Kind: "text"},
		{ChatID: "fb:live:731", ID: "possessive", SenderID: "fbp:731", TS: 5, Text: "My husband's friend is Hugo.", Kind: "text"},
		{ChatID: "fb:live:731", ID: "address", SenderID: "fbp:731", TS: 7, Text: "Jean, mon mari sera là.", Kind: "text"},
		{ChatID: "fb:live:731", ID: "other", SenderID: "fbp:731", TS: 6, Text: "Soțul ei se numește Victor.", Kind: "text"},
	}))
	for _, q := range []string{"soțul lui Camille", "Camille's husband", "le mari de Camille", "cum îl cheamă pe soțul lui Camille?"} {
		out, err := s.LookupContacts(ctx, q, "", "", 10)
		must(t, err)
		var names []string
		for _, m := range out.Mentions {
			if m.Name != "" {
				names = append(names, m.Name)
			}
			if m.Evidence.SourceMessageID == "other" {
				t.Errorf("unbound other: %v", m)
			}
		}
		if !slices.Equal(names, []string{"Félix"}) || len(out.Matches) != 0 {
			t.Errorf("query %q got %v, matches %v", q, names, out.Matches)
		}
	}
}

func TestContactLinkRejectsContradictoryLiveIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, chat, participant, sender string
		alternate, shouldLink           bool
	}{
		{name: "participant disagrees", chat: "archive", participant: "fbp:32"},
		{name: "incoming sender disagrees", chat: "archive", sender: "fbp:32"},
		{name: "live id disagrees", chat: "fb:live:32"},
		{name: "conflict still applies across chats", chat: "archive", participant: "fbp:32", alternate: true},
		{name: "consistent", chat: "archive", participant: "fbp:31", shouldLink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx := open(t), context.Background()
			must(t, s.UpsertContact(ctx, "p:lea", "Lea"))
			must(t, s.UpsertChat(ctx, Chat{ID: tc.chat, Kind: "individual", Name: "Lea", LastActivity: 30}))
			must(t, s.SetThreadKey(ctx, tc.chat, 31))
			must(t, s.UpsertMessages(ctx, []Message{
				{ChatID: tc.chat, ID: "history", SenderID: "p:lea", TS: 1, Text: "garden", Kind: "text"},
			}))
			if tc.alternate {
				// Another linked chat cannot override contradictory evidence
				// because a merge rewrites every occurrence of this slug.
				must(t, s.UpsertChat(ctx, Chat{ID: "also", Kind: "individual", Name: "Lea", LastActivity: 40}))
				must(t, s.SetThreadKey(ctx, "also", 33))
				must(t, s.UpsertParticipants(ctx, "also", []Contact{{ID: "p:lea"}}))
			}
			if tc.sender != "" {
				must(t, s.UpsertMessages(ctx, []Message{{ChatID: tc.chat, ID: "reply", SenderID: tc.sender, TS: 2, Text: "desk", Kind: "text"}}))
			}
			if tc.participant != "" {
				must(t, s.UpsertParticipants(ctx, tc.chat, []Contact{{ID: tc.participant}}))
			}
			// Exercise contradictory evidence even after owner confirmation.
			_, err := s.db.Exec("UPDATE chats SET link_confirmed = 1 WHERE fb_thread_key > 0")
			must(t, err)
			links, err := s.LinkIdentities(ctx)
			must(t, err)
			want := "p:lea"
			if tc.shouldLink {
				want = "fbp:31"
			}
			m, err := s.Message(ctx, tc.chat, "history")
			must(t, err)
			if got := s.CanonicalContactID("p:lea"); got != want || m.SenderID != want || (len(links) == 1) != tc.shouldLink {
				t.Fatalf("want %s, got %s, historical sender %s, links %v", want, got, m.SenderID, links)
			}
		})
	}
}

func TestContactDescriptionsGuardOwnerAndPrivateGroupSources(t *testing.T) {
	s, ctx := open(t), context.Background()
	for person, name := range map[string]string{
		"owner": "Josette Vale", "relative": "Éric Demo", "third": "Victor Demo", "private": "Eve Hidden", "mari": "Mari Shadow",
	} {
		must(t, s.UpsertContact(ctx, person, name))
	}
	must(t, s.UpsertChat(ctx, Chat{ID: "crew", Name: "Crew", Kind: "group", LastActivity: 25}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "crew", ID: "claim", SenderID: "private", TS: 1, Text: "Mon mari s’appelle Félix.", Kind: "text"},
	}))
	_, err := s.SetContactTag(ctx, "private", "private")
	must(t, err)
	_, err = s.UpsertContactFact(ctx, FactInput{ContactID: "third", Kind: "detail", Text: "violet fountain", SourceChatID: "crew", SourceMessageID: "claim"})
	must(t, err)
	_, _, err = s.SetContactNote(ctx, "relative", "Le mari de Josette")
	must(t, err)
	_, _, err = s.SetContactNote(ctx, "third", "Nu este soțul lui Josette")
	must(t, err)
	for _, tc := range []struct{ query, match string }{
		{"soțul lui Josette", "relative"}, {"Mari", "mari"}, {"violet fountain", ""}, {"soțul lui Eve Hidden", ""}, {"Eve Hidden", ""},
	} {
		got, err := s.LookupContacts(ctx, tc.query, "", "", 10)
		must(t, err)
		if len(got.Mentions) != 0 || (tc.match == "" && len(got.Matches) != 0) || (tc.match != "" && (len(got.Matches) != 1 || got.Matches[0].ContactID != tc.match)) {
			t.Errorf("query %q got %v", tc.query, got)
		}
	}
}
