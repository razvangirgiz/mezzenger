package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

func TestContactTagsAndNotes(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", Name: "Ana Pop", LastActivity: 30}))
	must(t, s.UpsertChat(ctx, Chat{ID: "grp", Kind: "group", Name: "Weekend", LastActivity: 20}))
	must(t, s.UpsertChat(ctx, Chat{ID: "quiet", Kind: "group", Name: "Quiet", LastActivity: 10}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ana", ID: "1", SenderID: "ana", TS: 30, Text: "salut", Kind: "text"},
		{ChatID: "grp", ID: "1", SenderID: "ana", TS: 20, Text: "ok", Kind: "text"},
	}))
	must(t, s.UpsertParticipants(ctx, "quiet", []Contact{{ID: "ana"}}))

	tags, err := s.SetContactTag(ctx, "ana", "  Rescue ")
	must(t, err)
	if len(tags) != 1 || tags[0].Tag.String() != TagRescue || tags[0].Source != SourceManual || tags[0].CreatedAt <= 0 {
		t.Fatalf("set: %+v", tags)
	}
	created := tags[0].CreatedAt
	tags, err = s.SetContactTag(ctx, "ana", "RESCUE")
	must(t, err)
	if len(tags) != 1 || tags[0].CreatedAt != created || tags[0].Source != SourceManual {
		t.Fatalf("second set changed the row: %+v", tags)
	}
	tags, err = s.SetContactTag(ctx, "ana", "Hot Lead")
	must(t, err)
	if len(tags) != 2 || tags[0].Tag.String() != "hot lead" || tags[1].Tag.String() != TagRescue {
		t.Fatalf("tags: %+v", tags)
	}

	note, updated, err := s.SetContactNote(ctx, "ana", "  likes big dogs\nweekends  ")
	must(t, err)
	if note != "likes big dogs\nweekends" || updated <= 0 {
		t.Fatalf("note: %q %d", note, updated)
	}
	profile, err := s.GetContact(ctx, "ana")
	must(t, err)
	if profile.Name != "Ana Pop" || profile.Note != note || len(profile.Tags) != 2 {
		t.Fatalf("profile: %+v", profile)
	}
	if ids := chatIDs(profile.Chats); ids != "ana,grp,quiet" {
		t.Fatalf("chats: %s", ids)
	}

	note, updated, err = s.SetContactNote(ctx, "ana", "   ")
	must(t, err)
	if note != "" || updated != 0 {
		t.Fatalf("cleared note: %q %d", note, updated)
	}
	profile, err = s.GetContact(ctx, "ana")
	must(t, err)
	if profile.Note != "" {
		t.Fatalf("note remained: %q", profile.Note)
	}

	tags, err = s.RemoveContactTag(ctx, "ana", "missing")
	must(t, err)
	if len(tags) != 2 {
		t.Fatalf("remove missing: %+v", tags)
	}
	tags, err = s.RemoveContactTag(ctx, "ana", "Rescue")
	must(t, err)
	if len(tags) != 1 || tags[0].Tag.String() != "hot lead" {
		t.Fatalf("removed: %+v", tags)
	}

	if _, err = s.SetContactTag(ctx, "nope", TagRescue); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing contact: %v", err)
	}
	if _, err = ParseContactTag("bad!"); err == nil {
		t.Fatal("punctuation accepted")
	}
	if _, err = ParseContactTag("   "); err == nil {
		t.Fatal("empty tag accepted")
	}
	if _, err = ParseContactTag(strings.Repeat("a", maxContactTagRunes+1)); err == nil {
		t.Fatal("long tag accepted")
	}
	if _, _, err = s.SetContactNote(ctx, "ana", strings.Repeat("a", maxContactNoteRunes+1)); err == nil {
		t.Fatal("long note accepted")
	}

	listed, err := s.ListContactsByTag(ctx, "HOT LEAD", 10)
	must(t, err)
	if len(listed) != 1 || listed[0].ID != "ana" || listed[0].Name != "Ana Pop" {
		t.Fatalf("list: %+v", listed)
	}
	none, err := s.ListContactsByTag(ctx, TagRescue, 10)
	must(t, err)
	if len(none) != 0 {
		t.Fatalf("rescue list: %+v", none)
	}
}

func TestContactTagFiltersChatsAndDigest(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana"))
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", LastActivity: 30, LastRead: 0}))
	must(t, s.UpsertChat(ctx, Chat{ID: "grp", Kind: "group", Name: "Weekend", LastActivity: 20, LastRead: 0}))
	must(t, s.UpsertChat(ctx, Chat{ID: "ion", Kind: "individual", LastActivity: 10, LastRead: 10}))
	must(t, s.UpsertChat(ctx, Chat{ID: "roster", Kind: "group", Name: "Roster", LastActivity: 5, LastRead: 5}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ana", ID: "1", SenderID: "ana", TS: 30, Text: "nou", Kind: "text"},
		{ChatID: "grp", ID: "1", SenderID: "ana", TS: 20, Text: "grup", Kind: "text"},
		{ChatID: "ion", ID: "1", SenderID: "ion", TS: 10, Text: "citit", Kind: "text"},
	}))
	must(t, s.ReplaceGroupMembers(ctx, "roster", []Contact{{ID: "ana", Name: "Ana"}}))
	_, err := s.SetContactTag(ctx, "ana", TagRescue)
	must(t, err)

	got, err := s.QueryChats(ctx, ChatQuery{Filter: "all", ContactTag: " Rescue ", Limit: 10})
	must(t, err)
	if joinedChatIDs(got) != "ana,grp,roster" {
		t.Fatalf("tagged chats: %s", joinedChatIDs(got))
	}
	groups, err := s.QueryChats(ctx, ChatQuery{Filter: "groups", ContactTag: TagRescue, Limit: 10})
	must(t, err)
	if joinedChatIDs(groups) != "grp,roster" {
		t.Fatalf("groups: %s", joinedChatIDs(groups))
	}
	unread, err := s.QueryChats(ctx, ChatQuery{Filter: "unread", ContactTag: TagRescue, Limit: 10})
	must(t, err)
	if joinedChatIDs(unread) != "ana,grp" {
		t.Fatalf("unread: %s", joinedChatIDs(unread))
	}
	if _, err = s.QueryChats(ctx, ChatQuery{ContactTag: "bad!", Limit: 10}); err == nil {
		t.Fatal("bad tag filter accepted")
	}

	page, err := s.QueryDigest(ctx, DigestQuery{ContactTag: TagRescue, Limit: 10})
	must(t, err)
	if digestIDs(page.Items) != "ana,grp,roster" || page.MatchingChats != 3 || page.MatchingUnreadChats != 2 {
		t.Fatalf("digest: ids=%s counts=%d unread=%d", digestIDs(page.Items), page.MatchingChats, page.MatchingUnreadChats)
	}
	none, err := s.QueryDigest(ctx, DigestQuery{ContactTag: TagPersonal, Limit: 10})
	must(t, err)
	if len(none.Items) != 0 || none.MatchingChats != 0 || none.MatchingMessages != 0 || none.MatchingUnreadMessages != 0 {
		t.Fatalf("empty digest: %+v", none)
	}
	narrow, err := s.QueryDigest(ctx, DigestQuery{ContactTag: TagRescue, Limit: 1})
	must(t, err)
	if len(narrow.Items) != 1 || narrow.Items[0].ID != "ana" || narrow.MatchingChats != 3 {
		t.Fatalf("digest page: %+v", narrow)
	}
	plain, err := s.Digest(ctx, 10)
	must(t, err)
	if digestIDs(plain) != "ana,grp,ion,roster" {
		t.Fatalf("unfiltered digest: %s", digestIDs(plain))
	}
}

func TestSuggestContactTags(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Rescue Ana"))
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertContact(ctx, "mia", "Mia"))
	must(t, s.UpsertContact(ctx, "leo", "Leo"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", Name: "Rescue Ana", LastActivity: 5}))
	must(t, s.UpsertChat(ctx, Chat{ID: "van", Kind: "group", Name: "Transport van", LastActivity: 4}))
	must(t, s.UpsertChat(ctx, Chat{ID: "home", Kind: "group", Name: "Personal", LastActivity: 3}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ana", ID: "1", SenderID: "ana", TS: 1, Text: "looking for a cat", Kind: "text"},
		{ChatID: "ana", ID: "2", SenderID: "ana", TS: 2, Text: "vreau să adopt un câine", Kind: "text"},
		{ChatID: "ana", ID: "3", SenderID: "me", FromMe: true, TS: 3, Text: "we do rescue transport", Kind: "text"},
		{ChatID: "ana", ID: "4", SenderID: "ion", TS: 4, Text: "how much is the fee?", Kind: "text"},
		{ChatID: "ana", ID: "5", SenderID: "mia", TS: 5, Text: "salut", Kind: "text"},
		{ChatID: "home", ID: "1", SenderID: "leo", TS: 6, Text: "hello", Kind: "text"},
	}))
	must(t, s.UpsertParticipants(ctx, "van", []Contact{{ID: "leo"}}))
	must(t, s.UpsertParticipants(ctx, "home", []Contact{{ID: "mia"}}))
	if _, err := s.db.Exec(`UPDATE messages SET intent = ? WHERE chat_id = ? AND id = ?`, intent.Adoption, "home", "1"); err != nil {
		t.Fatal(err)
	}

	got, err := s.SuggestContactTags(ctx, "")
	must(t, err)
	byContact := map[string][]TagSuggestion{}
	for _, sug := range got {
		if sug.Status != SuggestionPending || sug.ID == 0 || sug.Confidence <= 0 || sug.Confidence > 0.95 || sug.Reason == "" {
			t.Fatalf("proposal: %+v", sug)
		}
		byContact[sug.ContactID] = append(byContact[sug.ContactID], sug)
	}
	anaTags := suggestionTags(byContact["ana"])
	if anaTags != TagAdoptator {
		t.Fatalf("ana tags: %s (%v)", anaTags, byContact["ana"])
	}
	if !strings.Contains(byContact["ana"][0].Reason, intent.Adoption) || !strings.Contains(byContact["ana"][0].Reason, "caine") {
		t.Fatalf("ana reason: %q", byContact["ana"][0].Reason)
	}
	if suggestionTags(byContact["ion"]) != TagBuyer {
		t.Fatalf("price question: %s (%v)", suggestionTags(byContact["ion"]), byContact["ion"])
	}
	if strings.Contains(byContact["ion"][0].Reason, TagFurnizor) || strings.Contains(byContact["ion"][0].Reason, TagPersonal) {
		t.Fatalf("price question suggested the wrong tag: %+v", byContact["ion"])
	}
	if suggestionTags(byContact["mia"]) != "" {
		t.Fatalf("name or own message suggested a tag: %+v", byContact["mia"])
	}
	leo := byContact["leo"]
	if suggestionTags(leo) != TagAdoptator+","+TagTransport {
		t.Fatalf("leo: %+v", leo)
	}
	var transport TagSuggestion
	for _, sug := range leo {
		if sug.Tag.String() == TagTransport {
			transport = sug
		}
		if sug.Tag.String() == TagPersonal {
			t.Fatal("personal was suggested")
		}
	}
	if !strings.Contains(transport.Reason, "Transport van") {
		t.Fatalf("transport reason: %q", transport.Reason)
	}
	if transport.Confidence >= leoConfidence(leo, TagAdoptator) {
		t.Fatalf("group-only confidence should be below the intent match: %+v", leo)
	}

	again, err := s.SuggestContactTags(ctx, "ana")
	must(t, err)
	if len(again) != 1 || again[0].ID != byContact["ana"][0].ID || again[0].Tag.String() != TagAdoptator {
		t.Fatalf("rescan: %+v", again)
	}
	profile, err := s.GetContact(ctx, "ana")
	must(t, err)
	if len(profile.Tags) != 0 {
		t.Fatalf("suggestion wrote a tag: %+v", profile.Tags)
	}

	if _, err = s.db.Exec(`
		INSERT INTO contact_tag_suggestions (contact_id, tag, reason, confidence, status)
		VALUES ('mia', 'rescue', 'stale', 0.4, 'pending')`); err != nil {
		t.Fatal(err)
	}
	mia, err := s.SuggestContactTags(ctx, "mia")
	must(t, err)
	if len(mia) != 0 {
		t.Fatalf("stale proposal remained: %+v", mia)
	}
}

func TestSuggestionAcceptAndReject(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana"))
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", LastActivity: 2}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ana", ID: "1", SenderID: "ana", TS: 1, Text: "the rescue shelter can take the dog", Kind: "text"},
		{ChatID: "ana", ID: "2", SenderID: "ion", TS: 2, Text: "sunt furnizor", Kind: "text"},
	}))
	pending, err := s.SuggestContactTags(ctx, "")
	must(t, err)
	rescueID := suggestionID(t, pending, "ana", TagRescue)
	adoptID := suggestionID(t, pending, "ana", TagAdoptator)
	furnizorID := suggestionID(t, pending, "ion", TagFurnizor)

	if _, err = s.AcceptTagSuggestions(ctx, []int64{rescueID, 99999}); err == nil {
		t.Fatal("missing id was accepted")
	} else {
		var missing *MissingSuggestionError
		if !errors.As(err, &missing) || missing.ID != 99999 {
			t.Fatalf("missing id: %v", err)
		}
	}
	still, err := s.ListTagSuggestions(ctx, "", "")
	must(t, err)
	if len(still) != len(pending) {
		t.Fatalf("partial accept: %+v", still)
	}
	profile, err := s.GetContact(ctx, "ana")
	must(t, err)
	if len(profile.Tags) != 0 {
		t.Fatalf("failed batch wrote a tag: %+v", profile.Tags)
	}

	accepted, err := s.AcceptTagSuggestions(ctx, []int64{adoptID, rescueID})
	must(t, err)
	if len(accepted) != 2 || accepted[0].Status != SuggestionAccepted || accepted[1].Status != SuggestionAccepted {
		t.Fatalf("accepted: %+v", accepted)
	}
	profile, err = s.GetContact(ctx, "ana")
	must(t, err)
	if !hasTag(profile.Tags, TagAdoptator, SourceSuggestedAccepted) || !hasTag(profile.Tags, TagRescue, SourceSuggestedAccepted) {
		t.Fatalf("tags after accept: %+v", profile.Tags)
	}
	created := profile.Tags[0].CreatedAt
	if _, err = s.AcceptTagSuggestions(ctx, []int64{adoptID}); err != nil {
		t.Fatal(err)
	}
	profile, err = s.GetContact(ctx, "ana")
	must(t, err)
	if len(profile.Tags) != 2 || profile.Tags[0].CreatedAt != created {
		t.Fatalf("second accept changed the tag: %+v", profile.Tags)
	}
	left, err := s.ListTagSuggestions(ctx, "ana", "")
	must(t, err)
	if len(left) != 0 {
		t.Fatalf("accepted proposals still pending: %+v", left)
	}

	rejected, err := s.RejectTagSuggestions(ctx, []int64{rescueID})
	must(t, err)
	if len(rejected) != 1 || rejected[0].Status != SuggestionRejected {
		t.Fatalf("rejected: %+v", rejected)
	}
	profile, err = s.GetContact(ctx, "ana")
	must(t, err)
	if hasTag(profile.Tags, TagRescue, SourceSuggestedAccepted) || !hasTag(profile.Tags, TagAdoptator, SourceSuggestedAccepted) {
		t.Fatalf("after reject: %+v", profile.Tags)
	}
	again, err := s.SuggestContactTags(ctx, "ana")
	must(t, err)
	if suggestionTags(again) != "" {
		t.Fatalf("rejected proposal came back: %+v", again)
	}

	manual, err := s.SetContactTag(ctx, "ion", TagFurnizor)
	must(t, err)
	if len(manual) != 1 || manual[0].Source != SourceManual {
		t.Fatalf("manual: %+v", manual)
	}
	if _, err = s.RejectTagSuggestions(ctx, []int64{furnizorID}); err != nil {
		t.Fatal(err)
	}
	profile, err = s.GetContact(ctx, "ion")
	must(t, err)
	if !hasTag(profile.Tags, TagFurnizor, SourceManual) {
		t.Fatalf("reject removed a manual tag: %+v", profile.Tags)
	}
}

func TestContactTagsMigrationFromV10(t *testing.T) {
	path := t.TempDir() + "/v10.db"
	s := openAt(t, path)
	ctx := context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana"))
	must(t, s.UpsertChat(ctx, Chat{ID: "g", Kind: "group", Name: "Family", LastActivity: 10}))
	must(t, s.UpsertMessages(ctx, []Message{{ChatID: "g", ID: "1", SenderID: "ana", TS: 10, Text: "salut", Kind: "text"}}))
	must(t, s.ReplaceGroupMembers(ctx, "g", []Contact{{ID: "ana", Name: "Ana", Admin: true}}))
	_, err := s.SetChatLabel(ctx, "g", "personal")
	must(t, err)
	if _, err = s.db.Exec(`
		DROP TABLE IF EXISTS contact_tags;
		DROP TABLE IF EXISTS contact_notes;
		DROP TABLE IF EXISTS contact_tag_suggestions;
		PRAGMA user_version = 10`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	got, err := reopened.Messages(ctx, MessageRange{ChatID: "g", Limit: 10})
	must(t, err)
	if len(got) != 1 || got[0].Text != "salut" {
		t.Fatalf("message after upgrade: %+v", got)
	}
	labels, err := reopened.ChatLabels(ctx, "g")
	must(t, err)
	if strings.Join(labels, ",") != "personal" {
		t.Fatalf("labels after upgrade: %v", labels)
	}
	members, err := reopened.GroupMembers(ctx, "g")
	must(t, err)
	if len(members) != 1 || members[0].ID != "ana" || !members[0].Admin {
		t.Fatalf("roster after upgrade: %+v", members)
	}
	tags, err := reopened.SetContactTag(ctx, "ana", TagPersonal)
	must(t, err)
	if len(tags) != 1 || tags[0].Tag.String() != TagPersonal {
		t.Fatalf("tag after upgrade: %+v", tags)
	}
	if err = addContactTags(reopened.db.w); err != nil {
		t.Fatal(err)
	}
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version %d, want %d", version, schemaVersion)
	}
	got, err = reopened.Messages(ctx, MessageRange{ChatID: "g", Limit: 10})
	must(t, err)
	if len(got) != 1 || got[0].Text != "salut" {
		t.Fatalf("message after second migration: %+v", got)
	}
	must(t, reopened.Close())

	third := openAt(t, path)
	profile, err := third.GetContact(ctx, "ana")
	must(t, err)
	if len(profile.Tags) != 1 || profile.Tags[0].Tag.String() != TagPersonal {
		t.Fatalf("tag after reopen: %+v", profile.Tags)
	}
	if err = third.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("reopen version %d", version)
	}
}

func joinedChatIDs(chats []Chat) string {
	ids := make([]string, len(chats))
	for i, chat := range chats {
		ids[i] = chat.ID
	}
	return strings.Join(ids, ",")
}

func chatIDs(chats []ContactChat) string {
	ids := make([]string, len(chats))
	for i, chat := range chats {
		ids[i] = chat.ID
	}
	return strings.Join(ids, ",")
}

func digestIDs(chats []DigestChat) string {
	ids := make([]string, len(chats))
	for i, chat := range chats {
		ids[i] = chat.ID
	}
	return strings.Join(ids, ",")
}

func suggestionTags(list []TagSuggestion) string {
	tags := make([]string, len(list))
	for i, sug := range list {
		tags[i] = sug.Tag.String()
	}
	return strings.Join(tags, ",")
}

func suggestionID(t *testing.T, list []TagSuggestion, contact, tag string) int64 {
	t.Helper()
	for _, sug := range list {
		if sug.ContactID == contact && sug.Tag.String() == tag {
			return sug.ID
		}
	}
	t.Fatalf("no suggestion %s/%s in %+v", contact, tag, list)
	return 0
}

func hasTag(tags []ContactTagRecord, name string, source TagSource) bool {
	for _, tag := range tags {
		if tag.Tag.String() == name && tag.Source == source {
			return true
		}
	}
	return false
}

func leoConfidence(list []TagSuggestion, tag string) float64 {
	for _, sug := range list {
		if sug.Tag.String() == tag {
			return sug.Confidence
		}
	}
	return 0
}
