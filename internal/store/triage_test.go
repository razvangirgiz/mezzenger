package store

import (
	"context"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

func TestTriagePriceQuestionsSuggestBuyer(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ion", "Ion Pop"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ion", Kind: "individual", Name: "Ion Pop", LastActivity: 3}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ion", ID: "1", SenderID: "ion", TS: 1, Text: "How much is the fee?", Kind: "text"},
		{ChatID: "ion", ID: "2", SenderID: "ion", TS: 2, Text: "Cât costă?", Kind: "text"},
		{ChatID: "ion", ID: "3", SenderID: "ion", TS: 3, Text: "what is the price?", Kind: "text"},
	}))
	if _, err := s.db.Exec(`UPDATE messages SET intent = '' WHERE chat_id = ? AND id = ?`, "ion", "2"); err != nil {
		t.Fatal(err)
	}

	got, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if got.Scope != "recent" || got.Classified != 1 {
		t.Fatalf("scan: %+v", got)
	}
	if len(got.Chats) != 1 || got.Chats[0].Intent != intent.Price {
		t.Fatalf("chat signal: %+v", got.Chats)
	}
	if len(got.Contacts) != 1 || got.Contacts[0].ContactID != "ion" || got.Contacts[0].Signal != intent.Price {
		t.Fatalf("contact signal: %+v", got.Contacts)
	}
	if len(got.Intents) != 1 || got.Intents[0].Intent != intent.Price || got.Intents[0].Count != 3 {
		t.Fatalf("counts: %+v", got.Intents)
	}
	if len(got.Suggestions) != 1 || got.Suggestions[0].Tag.String() != TagBuyer || got.Suggestions[0].Status != SuggestionPending {
		t.Fatalf("suggestions: %+v", got.Suggestions)
	}
	if !strings.Contains(got.Suggestions[0].Reason, intent.Price) {
		t.Fatalf("reason: %q", got.Suggestions[0].Reason)
	}
	msgs, err := s.Messages(ctx, MessageRange{ChatID: "ion", Limit: 10})
	must(t, err)
	for _, m := range msgs {
		if m.Intent != intent.Price {
			t.Fatalf("message intent: %+v", m)
		}
	}
	chat, err := s.Chat(ctx, "ion")
	must(t, err)
	if chat.LatestIntent != intent.Price {
		t.Fatalf("latest intent: %q", chat.LatestIntent)
	}
	profile, err := s.GetContact(ctx, "ion")
	must(t, err)
	if len(profile.Tags) != 0 {
		t.Fatalf("suggestion wrote a tag: %+v", profile.Tags)
	}

	var rows int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM contact_tag_suggestions WHERE contact_id = 'ion' AND tag = 'buyer'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("buyer rows: %d", rows)
	}
}

func TestTriageIsIdempotent(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ion", "Ion Pop"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ion", Kind: "individual", Name: "Ion Pop", LastActivity: 2}))
	must(t, s.UpsertChat(ctx, Chat{ID: "other", Kind: "individual", Name: "Ion again", LastActivity: 4}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ion", ID: "1", SenderID: "ion", TS: 1, Text: "How much is the fee?", Kind: "text"},
		{ChatID: "ion", ID: "2", SenderID: "ion", TS: 2, Text: "Cât costă?", Kind: "text"},
		{ChatID: "other", ID: "1", SenderID: "ion", TS: 4, Text: "what is the price?", Kind: "text"},
	}))

	first, err := s.TriageInbox(ctx, TriageQuery{Scope: "recent"})
	must(t, err)
	if len(first.Suggestions) != 1 || first.Suggestions[0].Tag.String() != TagBuyer {
		t.Fatalf("first: %+v", first.Suggestions)
	}
	id := first.Suggestions[0].ID
	reason := first.Suggestions[0].Reason

	again, err := s.TriageInbox(ctx, TriageQuery{Scope: " Recent "})
	must(t, err)
	if again.Classified != 0 || len(again.Suggestions) != 1 {
		t.Fatalf("second: classified=%d suggestions=%+v", again.Classified, again.Suggestions)
	}
	if again.Suggestions[0].ID != id || again.Suggestions[0].Reason != reason || again.Suggestions[0].Tag.String() != TagBuyer {
		t.Fatalf("second changed the proposal: %+v", again.Suggestions[0])
	}
	viaSuggest, err := s.SuggestContactTags(ctx, "ion")
	must(t, err)
	if len(viaSuggest) != 1 || viaSuggest[0].ID != id {
		t.Fatalf("suggest_contact_tags duplicated the proposal: %+v", viaSuggest)
	}

	var rows int
	if err = s.db.QueryRow(`
		SELECT COUNT(*) FROM contact_tag_suggestions
		WHERE contact_id = 'ion' AND tag = 'buyer' AND reason = ?`, reason).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("duplicate buyer rows: %d", rows)
	}

	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "other", ID: "2", SenderID: "ion", TS: 5, Text: "and the invoice?", Kind: "text"},
	}))
	third, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if len(third.Suggestions) != 1 || third.Suggestions[0].ID != id {
		t.Fatalf("new message created a second proposal: %+v", third.Suggestions)
	}
	if third.Suggestions[0].Reason == reason || !strings.Contains(third.Suggestions[0].Reason, "4 messages") {
		t.Fatalf("reason was not refreshed: %q", third.Suggestions[0].Reason)
	}
}

func TestTriageNeverSuggestsPersonal(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana"))
	must(t, s.UpsertChat(ctx, Chat{ID: "home", Kind: "group", Name: "Family", LastActivity: 2}))
	must(t, s.UpsertParticipants(ctx, "home", []Contact{{ID: "ana"}}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "home", ID: "1", SenderID: "ana", TS: 1, Text: "this is just personal", Kind: "text"},
		{ChatID: "home", ID: "2", SenderID: "ana", TS: 2, Text: "see you tomorrow", Kind: "text"},
	}))

	got, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if len(got.Chats) != 1 || got.Chats[0].Intent != intent.Scheduling {
		t.Fatalf("scheduling signal: %+v", got.Chats)
	}
	if len(got.Contacts) != 1 || got.Contacts[0].Signal != intent.Scheduling {
		t.Fatalf("contact signal: %+v", got.Contacts)
	}
	if len(got.Suggestions) != 0 {
		t.Fatalf("scheduling or personal became a suggestion: %+v", got.Suggestions)
	}
	for _, sug := range got.Suggestions {
		if sug.Tag.String() == TagPersonal {
			t.Fatalf("personal was suggested: %+v", sug)
		}
	}
	profile, err := s.GetContact(ctx, "ana")
	must(t, err)
	if len(profile.Tags) != 0 {
		t.Fatalf("tags: %+v", profile.Tags)
	}
}

func TestTriageSpamDoesNotSuggest(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "spam", "Spammer"))
	must(t, s.UpsertChat(ctx, Chat{ID: "spam", Kind: "individual", Name: "Spammer", LastActivity: 4}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "spam", ID: "1", SenderID: "spam", TS: 1, Text: "click here adopt this dog you won", Kind: "text"},
		{ChatID: "spam", ID: "2", SenderID: "spam", TS: 2, Text: "free money how much is the price", Kind: "text"},
		{ChatID: "spam", ID: "3", SenderID: "spam", TS: 3, Text: "act now limited time offer", Kind: "text"},
		{ChatID: "spam", ID: "4", SenderID: "spam", TS: 4, Text: "hello", Kind: "text"},
	}))
	if _, err := s.db.Exec(`UPDATE messages SET intent = '' WHERE chat_id = 'spam'`); err != nil {
		t.Fatal(err)
	}

	got, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if got.Classified != 4 {
		t.Fatalf("classified: %d", got.Classified)
	}
	if len(got.Chats) != 1 || got.Chats[0].Intent != intent.Spam {
		t.Fatalf("chat signal: %+v", got.Chats)
	}
	if len(got.Contacts) != 1 || got.Contacts[0].Signal != intent.Spam {
		t.Fatalf("contact signal: %+v", got.Contacts)
	}
	if len(got.Suggestions) != 0 {
		t.Fatalf("spam suggested a tag: %+v", got.Suggestions)
	}
	msgs, err := s.Messages(ctx, MessageRange{ChatID: "spam", Limit: 10})
	must(t, err)
	spam := 0
	for _, m := range msgs {
		if m.Intent == intent.Spam {
			spam++
		}
	}
	if spam != 3 {
		t.Fatalf("spam labels: %+v", msgs)
	}
}

func TestTriageEmptyAndReadInbox(t *testing.T) {
	s, ctx := open(t), context.Background()
	empty, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if empty.Classified != 0 || len(empty.Chats) != 0 || len(empty.Suggestions) != 0 || len(empty.Contacts) != 0 {
		t.Fatalf("empty inbox: %+v", empty)
	}

	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ion", Kind: "individual", Name: "Ion", LastActivity: 2, LastRead: 2}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ion", ID: "1", SenderID: "ion", TS: 1, Text: "How much is the fee?", Kind: "text"},
		{ChatID: "ion", ID: "2", SenderID: "ion", TS: 2, Text: "salut", Kind: "text"},
	}))
	unread, err := s.TriageInbox(ctx, TriageQuery{Scope: "unread"})
	must(t, err)
	if len(unread.Chats) != 0 || len(unread.Suggestions) != 0 {
		t.Fatalf("read inbox on unread scope: %+v", unread)
	}

	hello, err := s.TriageInbox(ctx, TriageQuery{Scope: "recent", Limit: 10})
	must(t, err)
	if len(hello.Suggestions) != 1 || hello.Suggestions[0].Tag.String() != TagBuyer {
		t.Fatalf("recent still sees the price question: %+v", hello.Suggestions)
	}

	must(t, s.UpsertContact(ctx, "mia", "Mia"))
	must(t, s.UpsertChat(ctx, Chat{ID: "mia", Kind: "individual", Name: "Mia", LastActivity: 9, LastRead: 0}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "mia", ID: "1", SenderID: "mia", TS: 9, Text: "salut", Kind: "text"},
		{ChatID: "mia", ID: "2", SenderID: "me", FromMe: true, TS: 8, Text: "How much is the fee?", Kind: "text"},
	}))
	onlyHello, err := s.TriageInbox(ctx, TriageQuery{Scope: "unread", Limit: 1})
	must(t, err)
	if len(onlyHello.Chats) != 1 || onlyHello.Chats[0].ID != "mia" || len(onlyHello.Suggestions) != 0 {
		t.Fatalf("hello and own price question: %+v suggestions=%+v", onlyHello.Chats, onlyHello.Suggestions)
	}
}

func TestTriageSuggestionNeedsAccept(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ion", Kind: "individual", LastActivity: 1}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ion", ID: "1", SenderID: "ion", TS: 1, Text: "How much is the fee?", Kind: "text"},
	}))
	got, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if len(got.Suggestions) != 1 {
		t.Fatalf("suggestions: %+v", got.Suggestions)
	}
	id := got.Suggestions[0].ID
	profile, err := s.GetContact(ctx, "ion")
	must(t, err)
	if len(profile.Tags) != 0 {
		t.Fatalf("tag before accept: %+v", profile.Tags)
	}
	accepted, err := s.AcceptTagSuggestions(ctx, []int64{id})
	must(t, err)
	if len(accepted) != 1 || accepted[0].Status != SuggestionAccepted {
		t.Fatalf("accept: %+v", accepted)
	}
	profile, err = s.GetContact(ctx, "ion")
	must(t, err)
	if !hasTag(profile.Tags, TagBuyer, SourceSuggestedAccepted) || len(profile.Tags) != 1 {
		t.Fatalf("after accept: %+v", profile.Tags)
	}
	afterAccept, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if len(afterAccept.Suggestions) != 0 {
		t.Fatalf("accepted proposal is pending again: %+v", afterAccept.Suggestions)
	}
	profile, err = s.GetContact(ctx, "ion")
	must(t, err)
	if len(profile.Tags) != 1 || !hasTag(profile.Tags, TagBuyer, SourceSuggestedAccepted) {
		t.Fatalf("second triage changed the tag: %+v", profile.Tags)
	}
}

func TestTriageRejectStaysRejected(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ion", Kind: "individual", LastActivity: 1}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ion", ID: "1", SenderID: "ion", TS: 1, Text: "How much is the fee?", Kind: "text"},
	}))
	got, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	rejected, err := s.RejectTagSuggestions(ctx, []int64{got.Suggestions[0].ID})
	must(t, err)
	if len(rejected) != 1 || rejected[0].Status != SuggestionRejected {
		t.Fatalf("reject: %+v", rejected)
	}
	again, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if len(again.Suggestions) != 0 {
		t.Fatalf("rejected proposal came back: %+v", again.Suggestions)
	}
	profile, err := s.GetContact(ctx, "ion")
	must(t, err)
	if len(profile.Tags) != 0 {
		t.Fatalf("reject wrote a tag: %+v", profile.Tags)
	}
	var rows int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM contact_tag_suggestions WHERE contact_id = 'ion' AND tag = 'buyer'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("buyer rows: %d", rows)
	}
}

func TestTriageUsesStoreClassifier(t *testing.T) {
	s, ctx := open(t), context.Background()
	s.SetClassifier(fixedIntent{label: intent.Price})
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ion", Kind: "individual", LastActivity: 1}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ion", ID: "1", SenderID: "ion", TS: 1, Text: "hello", Kind: "text"},
	}))
	if _, err := s.db.Exec(`UPDATE messages SET intent = '' WHERE chat_id = 'ion'`); err != nil {
		t.Fatal(err)
	}
	got, err := s.TriageInbox(ctx, TriageQuery{})
	must(t, err)
	if got.Classified != 1 || len(got.Chats) != 1 || got.Chats[0].Intent != intent.Price {
		t.Fatalf("classifier was not used: %+v", got)
	}
	if len(got.Suggestions) != 1 || got.Suggestions[0].Tag.String() != TagBuyer {
		t.Fatalf("suggestions: %+v", got.Suggestions)
	}
	msg, err := s.Message(ctx, "ion", "1")
	must(t, err)
	if msg.Intent != intent.Price {
		t.Fatalf("stored intent: %q", msg.Intent)
	}
}

func TestTriageScopeAndGroupSender(t *testing.T) {
	s, ctx := open(t), context.Background()
	if _, err := s.TriageInbox(ctx, TriageQuery{Scope: "all"}); err == nil {
		t.Fatal("bad scope accepted")
	}
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "van", Kind: "group", Name: "Van", LastActivity: 1, LastRead: 0}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "van", ID: "1", SenderID: "ion", TS: 1, Text: "How much is the fee?", Kind: "text"},
		{ChatID: "van", ID: "2", SenderID: "stranger", TS: 2, Text: "la ce ora?", Kind: "text"},
	}))
	got, err := s.TriageInbox(ctx, TriageQuery{Scope: "unread"})
	must(t, err)
	if len(got.Chats) != 1 || got.Chats[0].Intent != intent.Price {
		t.Fatalf("group signal: %+v", got.Chats)
	}
	if len(got.Contacts) != 1 || got.Contacts[0].ContactID != "ion" || got.Contacts[0].Signal != intent.Price {
		t.Fatalf("stranger was rolled up: %+v", got.Contacts)
	}
	if len(got.Suggestions) != 1 || got.Suggestions[0].ContactID != "ion" || got.Suggestions[0].Tag.String() != TagBuyer {
		t.Fatalf("suggestions: %+v", got.Suggestions)
	}
	var facts int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM contact_facts`).Scan(&facts); err != nil {
		t.Fatal(err)
	}
	if facts != 0 {
		t.Fatalf("triage wrote facts: %d", facts)
	}
}

type fixedIntent struct{ label string }

func (f fixedIntent) Classify(string) string { return f.label }
