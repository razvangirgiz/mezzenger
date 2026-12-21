package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	maxFactRunes         = 500
	profileRecentLimit   = 8
	profileOpenLimit     = 100
	profileResolvedLimit = 10
	profilePendingLimit  = 20
)

// FactKind is what a remembered item is. The set is closed so a profile can
// tell an open question from a promise and from the next thing to do.
type FactKind string

const (
	FactAskedAbout FactKind = "asked_about"
	FactPromised   FactKind = "promised"
	FactNextStep   FactKind = "next_step"
	FactDetail     FactKind = "detail"
)

// FactStatus is the lifecycle of one fact. A next step starts open and stays
// in the table after it is closed, so the profile can still show what was done.
type FactStatus string

const (
	FactOpen     FactStatus = "open"
	FactResolved FactStatus = "resolved"
)

// FactOutcome says what a write did. Recording the same open text again does
// not insert a second row.
type FactOutcome string

const (
	OutcomeCreated         FactOutcome = "created"
	OutcomeUnchanged       FactOutcome = "unchanged"
	OutcomeUpdated         FactOutcome = "updated"
	OutcomeResolved        FactOutcome = "resolved"
	OutcomeAlreadyResolved FactOutcome = "already_resolved"
)

// ContactFact is one remembered item about a person.
type ContactFact struct {
	ID              int64
	ContactID       string
	Kind            FactKind
	Text            string
	Status          FactStatus
	SourceChatID    string
	SourceMessageID string
	CreatedAt       int64
	UpdatedAt       int64
	ResolvedAt      int64
}

// FactInput is a request to record or revise one fact.
// ID 0 records a fact. The same open contact, kind and text returns the
// existing row. A positive ID revises that row when it belongs to ContactID
// and is still open.
type FactInput struct {
	ID              int64
	ContactID       string
	Kind            string
	Text            string
	SourceChatID    string
	SourceMessageID string
}

// FactWriteResult is the stored row and whether the write inserted, revised,
// closed, or left it alone.
type FactWriteResult struct {
	Fact    ContactFact
	Outcome FactOutcome
}

// ProfileMessage is one recent message shown on a person's profile.
type ProfileMessage struct {
	ChatID   string
	ID       string
	SenderID string
	FromMe   bool
	TS       int64
	Text     string
	Kind     string
	Intent   string
}

// ContactSignals are values derived from messages. They are not stored on the
// contact. LastIntent is the intent of the newest message this person sent.
// LastContactedAt is the newest message in their one-to-one chats, or the
// newest message they sent in a group. UnreadMessages counts messages they
// sent after the chat's last read point.
type ContactSignals struct {
	LastIntent      string
	LastIntentAt    int64
	LastContactedAt int64
	LastFromMe      bool
	UnreadMessages  int
}

// PersonProfile is one person, the tags and note already stored for them,
// the facts recorded about them, and a short read of recent messages.
type PersonProfile struct {
	ContactProfile
	FacebookID     string
	Aliases        []string
	Groups         []ContactChat
	OpenFacts      []ContactFact
	FactsTruncated bool
	ResolvedFacts  []ContactFact
	Recent         []ProfileMessage
	Signals        ContactSignals
	// MergedIDs are older contact ids folded into this one, such as the
	// archive id of a person who is now known by their live Facebook id.
	MergedIDs []string
	// PendingFacts are fact proposals waiting for review.
	PendingFacts []FactProposal
}

// OpenNextSteps returns the open facts whose kind is next_step, in the same
// order as OpenFacts.
func (p PersonProfile) OpenNextSteps() []ContactFact {
	out := []ContactFact{}
	for _, fact := range p.OpenFacts {
		if fact.Kind == FactNextStep && fact.Status == FactOpen {
			out = append(out, fact)
		}
	}
	return out
}

// OpenNextStepContact is one person who has at least one open next step.
type OpenNextStepContact struct {
	ID             string
	Name           string
	UnreadMessages int
	Steps          []ContactFact
}

// MissingFactError is returned when a fact id is absent or belongs to a
// different contact. The two cases use the same error so an id cannot be
// used to confirm that some other person has that row.
type MissingFactError struct{ ID int64 }

func (e *MissingFactError) Error() string {
	return fmt.Sprintf("fact %d not found", e.ID)
}

// ParseFactKind accepts the four stored kinds. The match is case-insensitive.
func ParseFactKind(raw string) (FactKind, error) {
	kind := FactKind(strings.ToLower(strings.TrimSpace(raw)))
	switch kind {
	case FactAskedAbout, FactPromised, FactNextStep, FactDetail:
		return kind, nil
	default:
		return "", fmt.Errorf("kind %q: use asked_about, promised, next_step, or detail", strings.TrimSpace(raw))
	}
}

func (k FactKind) valid() bool {
	switch k {
	case FactAskedAbout, FactPromised, FactNextStep, FactDetail:
		return true
	default:
		return false
	}
}

func (st FactStatus) valid() bool {
	switch st {
	case FactOpen, FactResolved:
		return true
	default:
		return false
	}
}

func normalizeFactText(raw string) (string, error) {
	text := norm.NFC.String(strings.Join(strings.Fields(raw), " "))
	if text == "" {
		return "", errors.New("fact text is empty")
	}
	if utf8.RuneCountInString(text) > maxFactRunes {
		return "", fmt.Errorf("fact text is longer than %d characters", maxFactRunes)
	}
	return text, nil
}

func normalizeFactSource(chatID, messageID string) (string, string, error) {
	chatID = strings.TrimSpace(chatID)
	messageID = strings.TrimSpace(messageID)
	if chatID == "" && messageID == "" {
		return "", "", nil
	}
	if chatID == "" || messageID == "" {
		return "", "", errors.New("source_chat_id and source_message_id must both be set")
	}
	return chatID, messageID, nil
}

const factColumns = `id, contact_id, kind, body, status, source_chat_id, source_message_id, created_at, updated_at, resolved_at`

type factDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// UpsertContactFact records a fact or revises an open one. Nothing is sent
// to Facebook. The contact must already exist. A source message, when set,
// must already be in the archive.
func (s *Store) UpsertContactFact(ctx context.Context, in FactInput) (FactWriteResult, error) {
	contactID := s.CanonicalContactID(in.ContactID)
	if err := s.requireContact(ctx, contactID); err != nil {
		return FactWriteResult{}, err
	}
	kind, err := ParseFactKind(in.Kind)
	if err != nil {
		return FactWriteResult{}, err
	}
	body, err := normalizeFactText(in.Text)
	if err != nil {
		return FactWriteResult{}, err
	}
	chatID, messageID, err := normalizeFactSource(in.SourceChatID, in.SourceMessageID)
	if err != nil {
		return FactWriteResult{}, err
	}
	if err = s.requireSourceMessage(ctx, chatID, messageID); err != nil {
		return FactWriteResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return FactWriteResult{}, err
	}
	defer tx.Rollback()

	var result FactWriteResult
	if in.ID > 0 {
		result, err = reviseFact(ctx, tx, in.ID, contactID, kind, body, chatID, messageID)
	} else {
		result, err = insertFact(ctx, tx, contactID, kind, body, chatID, messageID)
	}
	if err != nil {
		return FactWriteResult{}, err
	}
	if err = tx.Commit(); err != nil {
		return FactWriteResult{}, err
	}
	return result, nil
}

// ResolveNextStep closes one open next step. Closing it again returns the
// same row. A fact of another kind stays open and returns an error.
func (s *Store) ResolveNextStep(ctx context.Context, contactID string, factID int64) (FactWriteResult, error) {
	contactID = s.CanonicalContactID(contactID)
	if err := s.requireContact(ctx, contactID); err != nil {
		return FactWriteResult{}, err
	}
	if factID <= 0 {
		return FactWriteResult{}, &MissingFactError{ID: factID}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return FactWriteResult{}, err
	}
	defer tx.Rollback()

	fact, err := factByID(ctx, tx, factID)
	if err != nil {
		return FactWriteResult{}, err
	}
	if fact.ContactID != contactID {
		return FactWriteResult{}, &MissingFactError{ID: factID}
	}
	if fact.Kind != FactNextStep {
		return FactWriteResult{}, fmt.Errorf("fact %d is %s, not a next_step", factID, fact.Kind)
	}
	switch fact.Status {
	case FactResolved:
		if err = tx.Commit(); err != nil {
			return FactWriteResult{}, err
		}
		return FactWriteResult{Fact: fact, Outcome: OutcomeAlreadyResolved}, nil
	case FactOpen:
	default:
		return FactWriteResult{}, fmt.Errorf("fact %d has status %q", factID, fact.Status)
	}
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `
		UPDATE contact_facts
		SET status = ?, resolved_at = ?, updated_at = ?
		WHERE id = ? AND status = ?`,
		string(FactResolved), now, now, factID, string(FactOpen)); err != nil {
		return FactWriteResult{}, err
	}
	fact, err = factByID(ctx, tx, factID)
	if err != nil {
		return FactWriteResult{}, err
	}
	if err = tx.Commit(); err != nil {
		return FactWriteResult{}, err
	}
	return FactWriteResult{Fact: fact, Outcome: OutcomeResolved}, nil
}

func (s *Store) requireSourceMessage(ctx context.Context, chatID, messageID string) error {
	if chatID == "" {
		return nil
	}
	if _, err := s.Message(ctx, chatID, messageID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("source message %q in chat %q not found", messageID, chatID)
		}
		return err
	}
	return nil
}

func insertFact(ctx context.Context, tx factDB, contactID string, kind FactKind, body, chatID, messageID string) (FactWriteResult, error) {
	existing, found, err := openFactByBody(ctx, tx, contactID, kind, body)
	if err != nil {
		return FactWriteResult{}, err
	}
	now := time.Now().UnixMilli()
	if found {
		if chatID != "" && (existing.SourceChatID != chatID || existing.SourceMessageID != messageID) {
			if _, err = tx.ExecContext(ctx, `
				UPDATE contact_facts
				SET source_chat_id = ?, source_message_id = ?, updated_at = ?
				WHERE id = ?`, chatID, messageID, now, existing.ID); err != nil {
				return FactWriteResult{}, err
			}
			existing.SourceChatID = chatID
			existing.SourceMessageID = messageID
			existing.UpdatedAt = now
			return FactWriteResult{Fact: existing, Outcome: OutcomeUpdated}, nil
		}
		return FactWriteResult{Fact: existing, Outcome: OutcomeUnchanged}, nil
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO contact_facts (
			contact_id, kind, body, status, source_chat_id, source_message_id, created_at, updated_at, resolved_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		contactID, string(kind), body, string(FactOpen), chatID, messageID, now, now)
	if err != nil {
		return FactWriteResult{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return FactWriteResult{}, err
	}
	fact, err := factByID(ctx, tx, id)
	if err != nil {
		return FactWriteResult{}, err
	}
	return FactWriteResult{Fact: fact, Outcome: OutcomeCreated}, nil
}

func reviseFact(ctx context.Context, tx factDB, id int64, contactID string, kind FactKind, body, chatID, messageID string) (FactWriteResult, error) {
	fact, err := factByID(ctx, tx, id)
	if err != nil {
		return FactWriteResult{}, err
	}
	if fact.ContactID != contactID {
		return FactWriteResult{}, &MissingFactError{ID: id}
	}
	if fact.Status != FactOpen {
		return FactWriteResult{}, fmt.Errorf("fact %d is resolved", id)
	}
	sourceSame := chatID == "" || (fact.SourceChatID == chatID && fact.SourceMessageID == messageID)
	if fact.Kind == kind && fact.Text == body && sourceSame {
		return FactWriteResult{Fact: fact, Outcome: OutcomeUnchanged}, nil
	}
	var other int64
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM contact_facts
		WHERE contact_id = ? AND kind = ? AND body = ? AND status = ? AND id <> ?`,
		contactID, string(kind), body, string(FactOpen), id).Scan(&other)
	if err == nil {
		return FactWriteResult{}, fmt.Errorf("an open %s fact with this text already exists", kind)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return FactWriteResult{}, err
	}
	now := time.Now().UnixMilli()
	nextChat, nextMessage := fact.SourceChatID, fact.SourceMessageID
	if chatID != "" {
		nextChat, nextMessage = chatID, messageID
	}
	if _, err = tx.ExecContext(ctx, `
		UPDATE contact_facts
		SET kind = ?, body = ?, source_chat_id = ?, source_message_id = ?, updated_at = ?
		WHERE id = ? AND status = ?`,
		string(kind), body, nextChat, nextMessage, now, id, string(FactOpen)); err != nil {
		return FactWriteResult{}, err
	}
	fact, err = factByID(ctx, tx, id)
	if err != nil {
		return FactWriteResult{}, err
	}
	return FactWriteResult{Fact: fact, Outcome: OutcomeUpdated}, nil
}

func openFactByBody(ctx context.Context, tx factDB, contactID string, kind FactKind, body string) (ContactFact, bool, error) {
	fact, err := scanFact(tx.QueryRowContext(ctx, `
		SELECT `+factColumns+` FROM contact_facts
		WHERE contact_id = ? AND kind = ? AND body = ? AND status = ?`,
		contactID, string(kind), body, string(FactOpen)))
	if errors.Is(err, sql.ErrNoRows) {
		return ContactFact{}, false, nil
	}
	if err != nil {
		return ContactFact{}, false, err
	}
	return fact, true, nil
}

func factByID(ctx context.Context, tx factDB, id int64) (ContactFact, error) {
	fact, err := scanFact(tx.QueryRowContext(ctx, `SELECT `+factColumns+` FROM contact_facts WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ContactFact{}, &MissingFactError{ID: id}
	}
	return fact, err
}

func scanFact(sc scanner) (ContactFact, error) {
	var (
		fact   ContactFact
		kind   string
		status string
	)
	if err := sc.Scan(
		&fact.ID, &fact.ContactID, &kind, &fact.Text, &status,
		&fact.SourceChatID, &fact.SourceMessageID, &fact.CreatedAt, &fact.UpdatedAt, &fact.ResolvedAt,
	); err != nil {
		return ContactFact{}, err
	}
	fact.Kind = FactKind(kind)
	fact.Status = FactStatus(status)
	if !fact.Kind.valid() {
		return ContactFact{}, fmt.Errorf("stored fact kind %q", kind)
	}
	if !fact.Status.valid() {
		return ContactFact{}, fmt.Errorf("stored fact status %q", status)
	}
	return fact, nil
}

func (s *Store) listFacts(ctx context.Context, query string, args ...any) ([]ContactFact, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ContactFact{}
	for rows.Next() {
		fact, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, fact)
	}
	return out, rows.Err()
}

// GetContactProfile returns one person's identity, tags, note, facts, open
// next steps and a short message context. Tags and the note come from the
// tables written by SetContactTag and SetContactNote.
func (s *Store) GetContactProfile(ctx context.Context, contactID string) (PersonProfile, error) {
	base, err := s.GetContact(ctx, contactID)
	if err != nil {
		return PersonProfile{}, err
	}
	profile := PersonProfile{
		ContactProfile: base,
		Aliases:        []string{},
		Groups:         []ContactChat{},
		OpenFacts:      []ContactFact{},
		ResolvedFacts:  []ContactFact{},
		Recent:         []ProfileMessage{},
	}
	profile.FacebookID, err = s.contactFacebookID(ctx, base.ID)
	if err != nil {
		return PersonProfile{}, err
	}
	profile.Aliases = aliasNames(base.Name, profile.FacebookID, base.Chats)
	profile.Groups = groupChats(base.Chats)

	profile.OpenFacts, profile.FactsTruncated, err = s.openFacts(ctx, base.ID)
	if err != nil {
		return PersonProfile{}, err
	}
	profile.ResolvedFacts, err = s.listFacts(ctx, `
		SELECT `+factColumns+` FROM contact_facts
		WHERE contact_id = ? AND status = ?
		ORDER BY resolved_at DESC, id DESC
		LIMIT ?`, base.ID, string(FactResolved), profileResolvedLimit)
	if err != nil {
		return PersonProfile{}, err
	}
	profile.Recent, err = s.contactRecent(ctx, base.ID, base.Chats, profileRecentLimit)
	if err != nil {
		return PersonProfile{}, err
	}
	profile.Signals, err = s.contactSignals(ctx, base.ID, base.Chats, profile.Recent)
	if err != nil {
		return PersonProfile{}, err
	}
	profile.MergedIDs, err = s.ContactAliases(ctx, base.ID)
	if err != nil {
		return PersonProfile{}, err
	}
	profile.PendingFacts, err = s.ListFactProposals(ctx, base.ID, "", profilePendingLimit)
	if err != nil {
		return PersonProfile{}, err
	}
	return profile, nil
}

func (s *Store) openFacts(ctx context.Context, contactID string) ([]ContactFact, bool, error) {
	facts, err := s.listFacts(ctx, `
		SELECT `+factColumns+` FROM contact_facts
		WHERE contact_id = ? AND status = ?
		ORDER BY CASE kind
			WHEN 'next_step' THEN 0
			WHEN 'promised' THEN 1
			WHEN 'asked_about' THEN 2
			WHEN 'detail' THEN 3
			ELSE 4
		END, created_at ASC, id ASC
		LIMIT ?`, contactID, string(FactOpen), profileOpenLimit+1)
	if err != nil {
		return nil, false, err
	}
	if len(facts) > profileOpenLimit {
		return facts[:profileOpenLimit], true, nil
	}
	return facts, false, nil
}

// ListOpenNextSteps returns people who have an open next step, the person
// with the oldest open step first. limit bounds people, not steps.
func (s *Store) ListOpenNextSteps(ctx context.Context, limit int) ([]OpenNextStepContact, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.name, MIN(f.created_at) AS oldest
		FROM contact_facts f
		JOIN contacts c ON c.id = f.contact_id
		WHERE f.kind = ? AND f.status = ?
		GROUP BY c.id, c.name
		ORDER BY oldest ASC, c.id ASC
		LIMIT ?`, string(FactNextStep), string(FactOpen), clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OpenNextStepContact{}
	order := []string{}
	index := map[string]int{}
	for rows.Next() {
		var person OpenNextStepContact
		var oldest int64
		if err = rows.Scan(&person.ID, &person.Name, &oldest); err != nil {
			return nil, err
		}
		person.Steps = []ContactFact{}
		index[person.ID] = len(out)
		order = append(order, person.ID)
		out = append(out, person)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(order)+2)
	args = append(args, string(FactNextStep), string(FactOpen))
	for _, id := range order {
		args = append(args, id)
	}
	steps, err := s.listFacts(ctx, `
		SELECT `+factColumns+` FROM contact_facts
		WHERE kind = ? AND status = ? AND contact_id IN (`+placeholders(len(order))+`)
		ORDER BY created_at ASC, id ASC`, args...)
	if err != nil {
		return nil, err
	}
	for _, step := range steps {
		i, ok := index[step.ContactID]
		if !ok {
			continue
		}
		out[i].Steps = append(out[i].Steps, step)
	}
	unread, err := s.unreadFromContacts(ctx, order)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].UnreadMessages = unread[out[i].ID]
	}
	return out, nil
}

func (s *Store) contactFacebookID(ctx context.Context, contactID string) (string, error) {
	if n := contactNumericID(contactID); digitsOnly(n) {
		return n, nil
	}
	var key int64
	err := s.db.QueryRowContext(ctx, `
		SELECT fb_thread_key FROM chats
		WHERE id = ? AND kind = 'individual'`, contactID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) || key <= 0 {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		return "", nil
	}
	return fmt.Sprintf("%d", key), nil
}

func digitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// aliasNames are display names already stored on this person's one-to-one
// chats. The archive keeps one name on the contact, so an older name only
// survives when a chat title still has it. Group titles are not aliases.
func aliasNames(contactName, facebookID string, chats []ContactChat) []string {
	seen := map[string]bool{}
	if folded := Fold(contactName); folded != "" {
		seen[folded] = true
	}
	out := []string{}
	for _, chat := range chats {
		if chat.Kind != "individual" {
			continue
		}
		name := strings.TrimSpace(chat.Name)
		if name == "" || PlaceholderDisplayName(name, facebookID) {
			continue
		}
		key := Fold(name)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func groupChats(chats []ContactChat) []ContactChat {
	out := []ContactChat{}
	for _, chat := range chats {
		if chat.Kind == "group" {
			out = append(out, chat)
		}
	}
	return out
}

func (s *Store) contactRecent(ctx context.Context, contactID string, chats []ContactChat, limit int) ([]ProfileMessage, error) {
	if limit <= 0 {
		limit = profileRecentLimit
	}
	chatIDs, individual := splitProfileChats(chats)
	if len(chatIDs) == 0 {
		return []ProfileMessage{}, nil
	}
	args := make([]any, 0, len(chatIDs)+len(individual)+2)
	for _, id := range chatIDs {
		args = append(args, id)
	}
	where := `chat_id IN (` + placeholders(len(chatIDs)) + `)`
	switch {
	case len(individual) == 0:
		where += ` AND sender_id = ? AND from_me = 0`
		args = append(args, contactID)
	case len(individual) != len(chatIDs):
		where += ` AND (chat_id IN (` + placeholders(len(individual)) + `) OR (sender_id = ? AND from_me = 0))`
		for _, id := range individual {
			args = append(args, id)
		}
		args = append(args, contactID)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat_id, id, sender_id, from_me, ts, text, kind, intent
		FROM messages
		WHERE `+where+`
		ORDER BY ts DESC, id DESC
		LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProfileMessage{}
	for rows.Next() {
		var msg ProfileMessage
		if err = rows.Scan(&msg.ChatID, &msg.ID, &msg.SenderID, &msg.FromMe, &msg.TS, &msg.Text, &msg.Kind, &msg.Intent); err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(out)
	return out, nil
}

func splitProfileChats(chats []ContactChat) (all, individual []string) {
	all = []string{}
	individual = []string{}
	seen := map[string]bool{}
	for _, chat := range chats {
		if chat.ID == "" || seen[chat.ID] {
			continue
		}
		seen[chat.ID] = true
		all = append(all, chat.ID)
		if chat.Kind == "individual" {
			individual = append(individual, chat.ID)
		}
	}
	return all, individual
}

func (s *Store) contactSignals(ctx context.Context, contactID string, chats []ContactChat, recent []ProfileMessage) (ContactSignals, error) {
	var sig ContactSignals
	if n := len(recent); n > 0 {
		last := recent[n-1]
		sig.LastContactedAt = last.TS
		sig.LastFromMe = last.FromMe
	}
	chatIDs, _ := splitProfileChats(chats)
	if len(chatIDs) > 0 {
		args := make([]any, 0, len(chatIDs)+1)
		for _, id := range chatIDs {
			args = append(args, id)
		}
		args = append(args, contactID)
		var label string
		var ts int64
		err := s.db.QueryRowContext(ctx, `
			SELECT intent, ts FROM messages
			WHERE chat_id IN (`+placeholders(len(chatIDs))+`)
			  AND sender_id = ? AND from_me = 0
			ORDER BY ts DESC, id DESC
			LIMIT 1`, args...).Scan(&label, &ts)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ContactSignals{}, err
		}
		if label != "" {
			sig.LastIntent = label
			sig.LastIntentAt = ts
		}
	}
	unread, err := s.unreadFromContacts(ctx, []string{contactID})
	if err != nil {
		return ContactSignals{}, err
	}
	sig.UnreadMessages = unread[contactID]
	return sig, nil
}

// unreadFromContacts counts what is unread "from" each person, the same way
// list_chats and unread_digest count it: inbound messages newer than the
// chat's last_read. A one-to-one chat with the person counts whole, whoever
// the stored sender is, so an archive id and a live id for one person cannot
// disagree. In a group only the person's own messages count.
func (s *Store) unreadFromContacts(ctx context.Context, ids []string) (map[string]int, error) {
	out := map[string]int{}
	ids = uniqueNonEmpty(ids)
	for _, id := range ids {
		var key int64
		if n := contactNumericID(id); digitsOnly(n) {
			if parsed, err := strconv.ParseInt(n, 10, 64); err == nil {
				key = parsed
			}
		}
		var n int
		err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM messages m
			JOIN chats c ON c.id = m.chat_id
			WHERE m.from_me = 0 AND m.ts > c.last_read AND m.kind != 'system'
			  AND (
				m.sender_id = ?1
				OR (c.kind = 'individual' AND (
					c.id = ?1
					OR (?2 > 0 AND c.fb_thread_key = ?2)
					OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = c.id AND cp.contact_id = ?1)
				))
			  )`, id, key).Scan(&n)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			out[id] = n
		}
	}
	return out, nil
}
