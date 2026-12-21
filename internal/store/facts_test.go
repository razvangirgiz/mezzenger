package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

func TestContactFactProfile(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "mihai", "Mihai"))
	must(t, s.UpsertContact(ctx, "fbp:222", "Zsófia"))
	must(t, s.UpsertContact(ctx, "quiet", "Liniște"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", Name: "Ana Maria", FBThreadKey: 42, LastActivity: 50, LastRead: 20}))
	must(t, s.UpsertChat(ctx, Chat{ID: "old", Kind: "individual", Name: "username", LastActivity: 5}))
	must(t, s.UpsertChat(ctx, Chat{ID: "num", Kind: "individual", Name: "42", LastActivity: 4}))
	must(t, s.UpsertChat(ctx, Chat{ID: "grp", Kind: "group", Name: "Transport", LastActivity: 40, LastRead: 0}))
	must(t, s.UpsertParticipants(ctx, "old", []Contact{{ID: "ana"}}))
	must(t, s.UpsertParticipants(ctx, "num", []Contact{{ID: "ana"}}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ana", ID: "m1", SenderID: "ana", TS: 15, Text: "salut", Kind: "text"},
		{ChatID: "ana", ID: "m2", SenderID: "me", FromMe: true, TS: 25, Text: "ok", Kind: "text"},
		{ChatID: "ana", ID: "m3", SenderID: "ana", TS: 30, Text: "Cât costă", Kind: "text"},
		{ChatID: "grp", ID: "g1", SenderID: "ana", TS: 35, Text: "vineri", Kind: "text"},
		{ChatID: "grp", ID: "g2", SenderID: "mihai", TS: 40, Text: "weekend plans", Kind: "text"},
	}))
	_, err := s.SetContactTag(ctx, "ana", TagRescue)
	must(t, err)
	note, _, err := s.SetContactNote(ctx, "ana", "likes big dogs")
	must(t, err)

	asked, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "asked_about", Text: "un cățel"})
	must(t, err)
	if asked.Outcome != OutcomeCreated || asked.Fact.Kind != FactAskedAbout || asked.Fact.Text != "un cățel" || asked.Fact.Status != FactOpen {
		t.Fatalf("asked: %+v", asked)
	}
	promised, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "promised", Text: "trimitem factura vineri"})
	must(t, err)
	step, err := s.UpsertContactFact(ctx, FactInput{
		ContactID: "ana", Kind: string(FactNextStep), Text: "  sună   înapoi  ",
		SourceChatID: "ana", SourceMessageID: "m3",
	})
	must(t, err)
	if step.Outcome != OutcomeCreated || step.Fact.Text != "sună înapoi" || step.Fact.SourceChatID != "ana" || step.Fact.SourceMessageID != "m3" {
		t.Fatalf("step: %+v", step)
	}
	again, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "next_step", Text: "sună înapoi"})
	must(t, err)
	if again.Outcome != OutcomeUnchanged || again.Fact.ID != step.Fact.ID || again.Fact.CreatedAt != step.Fact.CreatedAt || factCount(t, s) != 3 {
		t.Fatalf("duplicate: %+v count=%d", again, factCount(t, s))
	}
	cited, err := s.UpsertContactFact(ctx, FactInput{
		ContactID: "ana", Kind: "next_step", Text: "sună înapoi",
		SourceChatID: "grp", SourceMessageID: "g1",
	})
	must(t, err)
	if cited.Outcome != OutcomeUpdated || cited.Fact.ID != step.Fact.ID || cited.Fact.SourceMessageID != "g1" || cited.Fact.CreatedAt != step.Fact.CreatedAt {
		t.Fatalf("source refresh: %+v", cited)
	}

	profile, err := s.GetContactProfile(ctx, "ana")
	must(t, err)
	if profile.Name != "Ana Pop" || profile.FacebookID != "42" || profile.Note != note {
		t.Fatalf("identity: %+v", profile)
	}
	if strings.Join(profile.Aliases, ",") != "Ana Maria" {
		t.Fatalf("aliases: %v", profile.Aliases)
	}
	if len(profile.Groups) != 1 || profile.Groups[0].ID != "grp" || profile.Groups[0].Name != "Transport" {
		t.Fatalf("groups: %+v", profile.Groups)
	}
	if len(profile.Tags) != 1 || profile.Tags[0].Tag.String() != TagRescue {
		t.Fatalf("tags: %+v", profile.Tags)
	}
	if ids := factKinds(profile.OpenFacts); ids != "next_step,promised,asked_about" {
		t.Fatalf("open facts: %s", ids)
	}
	if steps := profile.OpenNextSteps(); len(steps) != 1 || steps[0].ID != step.Fact.ID || steps[0].Text != "sună înapoi" {
		t.Fatalf("open next steps: %+v", steps)
	}
	if profile.Signals.LastIntent != intent.Scheduling || profile.Signals.LastIntentAt != 35 {
		t.Fatalf("last intent: %+v", profile.Signals)
	}
	if profile.Signals.LastContactedAt != 35 || profile.Signals.LastFromMe || profile.Signals.UnreadMessages != 2 {
		t.Fatalf("signals: %+v", profile.Signals)
	}
	if got := recentText(profile.Recent); got != "salut|ok|Cât costă|vineri" {
		t.Fatalf("recent: %s", got)
	}
	if !profile.Recent[1].FromMe || profile.Recent[2].Intent != intent.Price {
		t.Fatalf("recent detail: %+v", profile.Recent)
	}

	zsofia, err := s.GetContactProfile(ctx, "fbp:222")
	must(t, err)
	if zsofia.Name != "Zsófia" || zsofia.FacebookID != "222" || len(zsofia.Recent) != 0 || zsofia.Signals.UnreadMessages != 0 || zsofia.Signals.LastIntent != "" {
		t.Fatalf("fbp profile: %+v signals=%+v", zsofia, zsofia.Signals)
	}
	quiet, err := s.GetContactProfile(ctx, "quiet")
	must(t, err)
	if quiet.Name != "Liniște" || len(quiet.Chats) != 0 || len(quiet.Recent) != 0 || quiet.Signals.LastContactedAt != 0 || quiet.Signals.UnreadMessages != 0 {
		t.Fatalf("quiet profile: %+v signals=%+v", quiet, quiet.Signals)
	}
	quietStep, err := s.UpsertContactFact(ctx, FactInput{ContactID: "quiet", Kind: "next_step", Text: "confirmă transportul"})
	must(t, err)
	if _, err = s.db.Exec(`UPDATE contact_facts SET created_at = ? WHERE id = ?`, int64(50), quietStep.Fact.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE contact_facts SET created_at = ? WHERE id = ?`, int64(100), step.Fact.ID); err != nil {
		t.Fatal(err)
	}
	waiting, err := s.ListOpenNextSteps(ctx, 10)
	must(t, err)
	if joinedWaiting(waiting) != "quiet,ana" {
		t.Fatalf("waiting: %s", joinedWaiting(waiting))
	}
	if waiting[0].Name != "Liniște" || waiting[0].UnreadMessages != 0 || waiting[0].Steps[0].Text != "confirmă transportul" {
		t.Fatalf("quiet waiting: %+v", waiting[0])
	}
	if waiting[1].UnreadMessages != 2 {
		t.Fatalf("ana unread on the list: %+v", waiting[1])
	}
	if _, err = s.UpsertContactFact(ctx, FactInput{ContactID: "mihai", Kind: "detail", Text: "șofer"}); err != nil {
		t.Fatal(err)
	}
	waiting, err = s.ListOpenNextSteps(ctx, 10)
	must(t, err)
	if joinedWaiting(waiting) != "quiet,ana" {
		t.Fatalf("detail joined the list: %s", joinedWaiting(waiting))
	}
	_ = promised
}

func TestContactFactEdges(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", Name: "Ana Pop", LastActivity: 10}))
	must(t, s.UpsertMessages(ctx, []Message{
		{ChatID: "ana", ID: "m1", SenderID: "ana", TS: 10, Text: "salut", Kind: "text"},
	}))

	if _, err := s.UpsertContactFact(ctx, FactInput{ContactID: "missing", Kind: "detail", Text: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing contact: %v", err)
	}
	if _, err := s.GetContactProfile(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing profile: %v", err)
	}
	if _, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "nope", Text: "x"}); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("bad kind: %v", err)
	}
	if _, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "detail", Text: "  \n\t "}); err == nil {
		t.Fatal("blank fact accepted")
	}
	if _, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "detail", Text: strings.Repeat("ă", maxFactRunes+1)}); err == nil {
		t.Fatal("long fact accepted")
	}
	if _, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "detail", Text: "x", SourceChatID: "ana"}); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("half source: %v", err)
	}
	if _, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "detail", Text: "x", SourceChatID: "ana", SourceMessageID: "missing"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing source: %v", err)
	}
	if n := factCount(t, s); n != 0 {
		t.Fatalf("failed writes stored %d facts", n)
	}

	body := "a promis un cățel"
	first, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "Next_Step", Text: body})
	must(t, err)
	if first.Fact.Kind != FactNextStep {
		t.Fatalf("kind fold: %+v", first.Fact)
	}
	folded, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "next_step", Text: "  " + norm.NFD.String(body) + "  "})
	must(t, err)
	if folded.Outcome != OutcomeUnchanged || folded.Fact.ID != first.Fact.ID || folded.Fact.Text != body || factCount(t, s) != 1 {
		t.Fatalf("unicode duplicate: %+v count=%d", folded, factCount(t, s))
	}
	otherKind, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "promised", Text: body})
	must(t, err)
	if otherKind.Fact.ID == first.Fact.ID || factCount(t, s) != 2 {
		t.Fatalf("same text of another kind reused the row: %+v", otherKind)
	}
	nasty, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "detail", Text: `'); DROP TABLE contacts; --`})
	must(t, err)
	if nasty.Fact.Text != `'); DROP TABLE contacts; --` {
		t.Fatalf("stored text: %q", nasty.Fact.Text)
	}
	if _, err = s.GetContact(ctx, "ana"); err != nil {
		t.Fatal(err)
	}

	revised, err := s.UpsertContactFact(ctx, FactInput{ID: first.Fact.ID, ContactID: "ana", Kind: "next_step", Text: "sună înapoi"})
	must(t, err)
	if revised.Outcome != OutcomeUpdated || revised.Fact.ID != first.Fact.ID || revised.Fact.Text != "sună înapoi" || factCount(t, s) != 3 {
		t.Fatalf("revise: %+v count=%d", revised, factCount(t, s))
	}
	if _, err = s.UpsertContactFact(ctx, FactInput{ID: first.Fact.ID, ContactID: "ion", Kind: "next_step", Text: "altceva"}); !errors.As(err, new(*MissingFactError)) {
		t.Fatalf("revise across contacts: %v", err)
	}
	if _, err = s.UpsertContactFact(ctx, FactInput{ID: 999, ContactID: "ana", Kind: "detail", Text: "nope"}); !errors.As(err, new(*MissingFactError)) {
		t.Fatalf("missing fact: %v", err)
	}
	kept, err := s.GetContactProfile(ctx, "ana")
	must(t, err)
	if len(kept.OpenNextSteps()) != 1 || kept.OpenNextSteps()[0].Text != "sună înapoi" {
		t.Fatalf("cross-contact revise changed the fact: %+v", kept.OpenNextSteps())
	}
	if _, err = s.UpsertContactFact(ctx, FactInput{ID: revised.Fact.ID, ContactID: "ana", Kind: "promised", Text: body}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("collision: %v", err)
	}

	if _, err = s.ResolveNextStep(ctx, "missing", revised.Fact.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolve missing contact: %v", err)
	}
	if _, err = s.ResolveNextStep(ctx, "ion", revised.Fact.ID); !errors.As(err, new(*MissingFactError)) {
		t.Fatalf("resolve across contacts: %v", err)
	}
	if _, err = s.ResolveNextStep(ctx, "ana", otherKind.Fact.ID); err == nil || !strings.Contains(err.Error(), "not a next_step") {
		t.Fatalf("resolve promised: %v", err)
	}
	still, err := s.GetContactProfile(ctx, "ana")
	must(t, err)
	if len(still.OpenNextSteps()) != 1 || len(still.ResolvedFacts) != 0 {
		t.Fatalf("rejected resolve changed the profile: open=%d closed=%d", len(still.OpenNextSteps()), len(still.ResolvedFacts))
	}

	closed, err := s.ResolveNextStep(ctx, "ana", revised.Fact.ID)
	must(t, err)
	if closed.Outcome != OutcomeResolved || closed.Fact.Status != FactResolved || closed.Fact.ResolvedAt <= 0 {
		t.Fatalf("close: %+v", closed.Fact)
	}
	second, err := s.ResolveNextStep(ctx, "ana", revised.Fact.ID)
	must(t, err)
	if second.Outcome != OutcomeAlreadyResolved || second.Fact.ResolvedAt != closed.Fact.ResolvedAt {
		t.Fatalf("second close: %+v", second)
	}
	waiting, err := s.ListOpenNextSteps(ctx, 10)
	must(t, err)
	if len(waiting) != 0 {
		t.Fatalf("closed step still listed: %+v", waiting)
	}
	profile, err := s.GetContactProfile(ctx, "ana")
	must(t, err)
	if len(profile.OpenNextSteps()) != 0 || len(profile.ResolvedFacts) != 1 || profile.ResolvedFacts[0].Text != "sună înapoi" {
		t.Fatalf("profile after close: open=%+v closed=%+v", profile.OpenNextSteps(), profile.ResolvedFacts)
	}
	if _, err = s.UpsertContactFact(ctx, FactInput{ID: revised.Fact.ID, ContactID: "ana", Kind: "next_step", Text: "din nou"}); err == nil || !strings.Contains(err.Error(), "resolved") {
		t.Fatalf("revise resolved: %v", err)
	}
	reopened, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "next_step", Text: "sună înapoi"})
	must(t, err)
	if reopened.Outcome != OutcomeCreated || reopened.Fact.ID == revised.Fact.ID || reopened.Fact.Status != FactOpen {
		t.Fatalf("record after close: %+v", reopened)
	}
	waiting, err = s.ListOpenNextSteps(ctx, 10)
	must(t, err)
	if joinedWaiting(waiting) != "ana" || waiting[0].Steps[0].ID != reopened.Fact.ID {
		t.Fatalf("reopened list: %+v", waiting)
	}

	demoted, err := s.UpsertContactFact(ctx, FactInput{ID: reopened.Fact.ID, ContactID: "ana", Kind: "detail", Text: "notă"})
	must(t, err)
	if demoted.Fact.Kind != FactDetail || demoted.Fact.Status != FactOpen {
		t.Fatalf("demote: %+v", demoted.Fact)
	}
	waiting, err = s.ListOpenNextSteps(ctx, 10)
	must(t, err)
	if len(waiting) != 0 {
		t.Fatalf("demoted step still listed: %+v", waiting)
	}
}

func TestContactFactOpenCapKeepsNextStep(t *testing.T) {
	s, ctx := open(t), context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana"))
	for i := 0; i < profileOpenLimit+1; i++ {
		_, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "detail", Text: fmt.Sprintf("detail %d", i)})
		must(t, err)
	}
	step, err := s.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "next_step", Text: "sună înapoi"})
	must(t, err)
	profile, err := s.GetContactProfile(ctx, "ana")
	must(t, err)
	if !profile.FactsTruncated || len(profile.OpenFacts) != profileOpenLimit {
		t.Fatalf("cap: truncated=%v len=%d", profile.FactsTruncated, len(profile.OpenFacts))
	}
	steps := profile.OpenNextSteps()
	if len(steps) != 1 || steps[0].ID != step.Fact.ID || steps[0].Text != "sună înapoi" {
		t.Fatalf("cap dropped the next step: %+v", steps)
	}
	waiting, err := s.ListOpenNextSteps(ctx, 10)
	must(t, err)
	if joinedWaiting(waiting) != "ana" || len(waiting[0].Steps) != 1 {
		t.Fatalf("list under the cap: %+v", waiting)
	}
}

func TestContactFactsMigrationFromV12(t *testing.T) {
	path := t.TempDir() + "/v12.db"
	s := openAt(t, path)
	ctx := context.Background()
	must(t, s.UpsertContact(ctx, "ana", "Ana Pop"))
	must(t, s.UpsertContact(ctx, "ion", "Ion"))
	must(t, s.UpsertChat(ctx, Chat{ID: "ana", Kind: "individual", Name: "Ana Pop", LastActivity: 20}))
	must(t, s.UpsertMessages(ctx, []Message{{
		ChatID: "ana", ID: "m1", SenderID: "ana", TS: 20, Text: "Zsófia, salut", Kind: "text",
	}}))
	must(t, s.UpsertAttachment(ctx, Attachment{
		ChatID: "ana", MessageID: "m1", Ordinal: 0, Path: "/tmp/a.jpg", Mime: "image/jpeg", Size: 10, Kind: "image",
	}))
	must(t, s.UpsertAttachment(ctx, Attachment{
		ChatID: "ana", MessageID: "m1", Ordinal: 1, Path: "/tmp/b.jpg", Mime: "image/jpeg", Size: 11, Kind: "image",
	}))
	_, err := s.SetContactTag(ctx, "ana", TagRescue)
	must(t, err)
	_, _, err = s.SetContactNote(ctx, "ana", "îi place câinele")
	must(t, err)
	if _, err = s.db.Exec(`DROP TABLE contact_facts; PRAGMA user_version = 12`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version %d, want %d", version, schemaVersion)
	}
	var contacts int
	if err = reopened.db.QueryRow(`SELECT COUNT(*) FROM contacts`).Scan(&contacts); err != nil {
		t.Fatal(err)
	}
	if contacts != 2 {
		t.Fatalf("contacts after upgrade: %d", contacts)
	}
	profile, err := reopened.GetContact(ctx, "ana")
	must(t, err)
	if profile.Name != "Ana Pop" || profile.Note != "îi place câinele" || len(profile.Tags) != 1 || profile.Tags[0].Tag.String() != TagRescue {
		t.Fatalf("contact after upgrade: %+v", profile)
	}
	if _, err = reopened.GetContact(ctx, "ion"); err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Messages(ctx, MessageRange{ChatID: "ana", Limit: 10})
	must(t, err)
	if len(got) != 1 || got[0].Text != "Zsófia, salut" {
		t.Fatalf("message after upgrade: %+v", got)
	}
	files, err := reopened.Attachments(ctx, "ana", "m1")
	must(t, err)
	if len(files) != 2 || files[0].Ordinal != 0 || files[0].Path != "/tmp/a.jpg" || files[1].Ordinal != 1 || files[1].Path != "/tmp/b.jpg" {
		t.Fatalf("attachments after upgrade: %+v", files)
	}
	if n := factCount(t, reopened); n != 0 {
		t.Fatalf("upgrade invented %d facts", n)
	}
	wrote, err := reopened.UpsertContactFact(ctx, FactInput{ContactID: "ana", Kind: "next_step", Text: "sună înapoi"})
	must(t, err)
	if wrote.Outcome != OutcomeCreated {
		t.Fatalf("fact after upgrade: %+v", wrote)
	}
	if _, err = reopened.db.Exec(`
		INSERT INTO contact_facts (contact_id, kind, body, status, created_at, updated_at)
		VALUES ('ana', 'next_step', 'sună înapoi', 'open', 1, 1)`); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("duplicate open fact: %v", err)
	}
	if err = addContactFacts(reopened.db.w); err != nil {
		t.Fatal(err)
	}
	if n := factCount(t, reopened); n != 1 {
		t.Fatalf("second migration changed facts: %d", n)
	}
	must(t, reopened.Close())

	third := openAt(t, path)
	if err = third.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("reopen version %d", version)
	}
	profile, err = third.GetContact(ctx, "ana")
	must(t, err)
	if profile.Note != "îi place câinele" || len(profile.Tags) != 1 {
		t.Fatalf("contact after second open: %+v", profile)
	}
	full, err := third.GetContactProfile(ctx, "ana")
	must(t, err)
	if len(full.OpenNextSteps()) != 1 || full.OpenNextSteps()[0].Text != "sună înapoi" || full.Name != "Ana Pop" {
		t.Fatalf("fact after second open: %+v", full.OpenNextSteps())
	}
	files, err = third.Attachments(ctx, "ana", "m1")
	must(t, err)
	if len(files) != 2 || files[1].Path != "/tmp/b.jpg" {
		t.Fatalf("attachments after second open: %+v", files)
	}
}

func factCount(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM contact_facts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func factKinds(facts []ContactFact) string {
	kinds := make([]string, len(facts))
	for i, fact := range facts {
		kinds[i] = string(fact.Kind)
	}
	return strings.Join(kinds, ",")
}

func recentText(msgs []ProfileMessage) string {
	parts := make([]string, len(msgs))
	for i, msg := range msgs {
		parts[i] = msg.Text
	}
	return strings.Join(parts, "|")
}

func joinedWaiting(people []OpenNextStepContact) string {
	ids := make([]string, len(people))
	for i, person := range people {
		ids[i] = person.ID
	}
	return strings.Join(ids, ",")
}
