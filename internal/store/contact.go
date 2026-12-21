package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxContactTagRunes  = 32
	maxContactNoteRunes = 4000
	maxSuggestionBatch  = 100

	// TagRescue, TagAdoptator, TagBuyer, TagPersonal, TagTransport and
	// TagFurnizor are the tags the tools talk about. Any other lowercase tag
	// is still valid. personal is only set by hand.
	TagRescue    = "rescue"
	TagAdoptator = "adoptator"
	TagBuyer     = "buyer"
	TagPersonal  = "personal"
	TagTransport = "transport"
	TagFurnizor  = "furnizor"
)

// SuggestedContactTags is the tag list shown to operators. The scanner proposes
// rescue, adoptator, buyer, transport and furnizor. personal is manual.
// buyer is proposed from price_question, not from the word "buyer".
func SuggestedContactTags() []string {
	return []string{TagRescue, TagAdoptator, TagBuyer, TagPersonal, TagTransport, TagFurnizor}
}

// TagSource records how a contact tag was applied.
type TagSource string

const (
	SourceManual            TagSource = "manual"
	SourceSuggestedAccepted TagSource = "suggested_accepted"
)

// SuggestionStatus is the review state of a proposed tag. A proposal is not a
// tag. Only accepted writes a contact_tags row.
type SuggestionStatus string

const (
	SuggestionPending  SuggestionStatus = "pending"
	SuggestionAccepted SuggestionStatus = "accepted"
	SuggestionRejected SuggestionStatus = "rejected"
)

// ContactTag is a normalized tag. The zero value is invalid.
type ContactTag struct{ v string }

func (t ContactTag) String() string { return t.v }

// ParseContactTag lowercases and collapses whitespace. Letters, digits,
// spaces, hyphens and underscores are kept. Spaces are not turned into hyphens.
func ParseContactTag(raw string) (ContactTag, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	raw = strings.Join(strings.Fields(raw), " ")
	if raw == "" {
		return ContactTag{}, errors.New("tag is empty")
	}
	if utf8.RuneCountInString(raw) > maxContactTagRunes {
		return ContactTag{}, fmt.Errorf("tag %q is longer than %d characters", raw, maxContactTagRunes)
	}
	for _, r := range raw {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == ' ', r == '-', r == '_':
		default:
			return ContactTag{}, fmt.Errorf("tag %q: use letters, digits, spaces, hyphens and underscores", raw)
		}
	}
	return ContactTag{v: raw}, nil
}

func (st SuggestionStatus) valid() bool {
	switch st {
	case SuggestionPending, SuggestionAccepted, SuggestionRejected:
		return true
	default:
		return false
	}
}

// ContactTagRecord is one tag stored on a person.
type ContactTagRecord struct {
	Tag       ContactTag
	Source    TagSource
	CreatedAt int64
}

// ContactChat is a conversation a person takes part in.
type ContactChat struct {
	ID           string
	Name         string
	Kind         string
	LastActivity int64
}

// ContactProfile is a person, their tags, their note and the chats they are in.
type ContactProfile struct {
	ID            string
	Name          string
	Tags          []ContactTagRecord
	Note          string
	NoteUpdatedAt int64
	Chats         []ContactChat
}

// TagSuggestion is a proposed tag that is not applied until it is accepted.
type TagSuggestion struct {
	ID         int64
	ContactID  string
	Tag        ContactTag
	Reason     string
	Confidence float64
	Status     SuggestionStatus
}

// MissingSuggestionError is returned when a suggestion id is not in the archive.
type MissingSuggestionError struct{ ID int64 }

func (e *MissingSuggestionError) Error() string {
	return fmt.Sprintf("suggestion %d not found", e.ID)
}

// chatHasTaggedContact matches chats aliased as c to contacts that carry one tag.
// The single placeholder is the tag. A chat matches when its id is that contact,
// the contact is a participant or group member, or they sent a message in it.
const chatHasTaggedContact = `EXISTS (
	SELECT 1 FROM contact_tags ctag
	WHERE ctag.tag = ?
	  AND (
		ctag.contact_id = c.id
		OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = c.id AND cp.contact_id = ctag.contact_id)
		OR EXISTS (SELECT 1 FROM group_members gm WHERE gm.chat_id = c.id AND gm.contact_id = ctag.contact_id)
		OR EXISTS (SELECT 1 FROM messages mx WHERE mx.chat_id = c.id AND mx.sender_id = ctag.contact_id AND mx.from_me = 0)
	  )
)`

func (s *Store) requireContact(ctx context.Context, id string) error {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM contacts WHERE id = ?`, id).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("contact %q: %w", id, ErrNotFound)
	}
	return err
}

// SetContactTag adds a manual tag. Adding it again leaves the existing row,
// including a tag that was accepted from a suggestion.
func (s *Store) SetContactTag(ctx context.Context, contactID, raw string) ([]ContactTagRecord, error) {
	tag, err := ParseContactTag(raw)
	if err != nil {
		return nil, err
	}
	contactID = s.CanonicalContactID(contactID)
	if err = s.requireContact(ctx, contactID); err != nil {
		return nil, err
	}
	if _, err = s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO contact_tags (contact_id, tag, source, created_at)
		VALUES (?, ?, ?, ?)`, contactID, tag.String(), string(SourceManual), time.Now().UnixMilli()); err != nil {
		return nil, err
	}
	return s.ContactTags(ctx, contactID)
}

// RemoveContactTag drops a tag whatever its source. The suggestion row, if any,
// is left as it is.
func (s *Store) RemoveContactTag(ctx context.Context, contactID, raw string) ([]ContactTagRecord, error) {
	tag, err := ParseContactTag(raw)
	if err != nil {
		return nil, err
	}
	contactID = s.CanonicalContactID(contactID)
	if err = s.requireContact(ctx, contactID); err != nil {
		return nil, err
	}
	if _, err = s.db.ExecContext(ctx, `DELETE FROM contact_tags WHERE contact_id = ? AND tag = ?`, contactID, tag.String()); err != nil {
		return nil, err
	}
	return s.ContactTags(ctx, contactID)
}

// SetContactNote replaces the person's note. Blank text deletes it.
func (s *Store) SetContactNote(ctx context.Context, contactID, note string) (string, int64, error) {
	contactID = s.CanonicalContactID(contactID)
	if err := s.requireContact(ctx, contactID); err != nil {
		return "", 0, err
	}
	note = strings.TrimSpace(note)
	if note == "" {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM contact_notes WHERE contact_id = ?`, contactID); err != nil {
			return "", 0, err
		}
		return "", 0, nil
	}
	if utf8.RuneCountInString(note) > maxContactNoteRunes {
		return "", 0, fmt.Errorf("note is longer than %d characters", maxContactNoteRunes)
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO contact_notes (contact_id, note, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(contact_id) DO UPDATE SET note = excluded.note, updated_at = excluded.updated_at`,
		contactID, note, now); err != nil {
		return "", 0, err
	}
	return note, now, nil
}

// ContactTags returns the person's tags, sorted by tag.
func (s *Store) ContactTags(ctx context.Context, contactID string) ([]ContactTagRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tag, source, created_at FROM contact_tags
		WHERE contact_id = ? ORDER BY tag`, contactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ContactTagRecord{}
	for rows.Next() {
		rec, err := scanTagRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func scanTagRecord(sc scanner) (ContactTagRecord, error) {
	var (
		tag     string
		source  string
		created int64
	)
	if err := sc.Scan(&tag, &source, &created); err != nil {
		return ContactTagRecord{}, err
	}
	return tagRecord(tag, source, created)
}

func tagRecord(tag, source string, created int64) (ContactTagRecord, error) {
	parsed, err := ParseContactTag(tag)
	if err != nil {
		return ContactTagRecord{}, fmt.Errorf("stored tag %q: %w", tag, err)
	}
	rec := ContactTagRecord{Tag: parsed, Source: TagSource(source), CreatedAt: created}
	switch rec.Source {
	case SourceManual, SourceSuggestedAccepted:
		return rec, nil
	default:
		return ContactTagRecord{}, fmt.Errorf("stored tag source %q", source)
	}
}

// GetContact returns the person, their tags, their note and chats they are in.
func (s *Store) GetContact(ctx context.Context, contactID string) (ContactProfile, error) {
	contactID = s.CanonicalContactID(contactID)
	var profile ContactProfile
	err := s.db.QueryRowContext(ctx, `SELECT id, name FROM contacts WHERE id = ?`, contactID).Scan(&profile.ID, &profile.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return ContactProfile{}, fmt.Errorf("contact %q: %w", contactID, ErrNotFound)
	}
	if err != nil {
		return ContactProfile{}, err
	}
	profile.Tags, err = s.ContactTags(ctx, contactID)
	if err != nil {
		return ContactProfile{}, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT note, updated_at FROM contact_notes WHERE contact_id = ?`, contactID).Scan(&profile.Note, &profile.NoteUpdatedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ContactProfile{}, err
	}
	profile.Chats, err = s.contactChats(ctx, contactID)
	if err != nil {
		return ContactProfile{}, err
	}
	return profile, nil
}

func (s *Store) contactChats(ctx context.Context, contactID string) ([]ContactChat, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, COALESCE(NULLIF(c.name, ''), ct.name, ''), c.kind,
			MAX(c.last_activity, COALESCE((SELECT MAX(ts) FROM messages WHERE chat_id = c.id), 0))
		FROM chats c
		LEFT JOIN contacts ct ON ct.id = c.id
		WHERE c.id = ?
		   OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = c.id AND cp.contact_id = ?)
		   OR EXISTS (SELECT 1 FROM group_members gm WHERE gm.chat_id = c.id AND gm.contact_id = ?)
		   OR EXISTS (SELECT 1 FROM messages mx WHERE mx.chat_id = c.id AND mx.sender_id = ? AND mx.from_me = 0)
		ORDER BY 4 DESC, c.id ASC`, contactID, contactID, contactID, contactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ContactChat{}
	for rows.Next() {
		var c ContactChat
		if err = rows.Scan(&c.ID, &c.Name, &c.Kind, &c.LastActivity); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListContactsByTag returns people who have the tag, ordered by name.
func (s *Store) ListContactsByTag(ctx context.Context, raw string, limit int) ([]ContactProfile, error) {
	tag, err := ParseContactTag(raw)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.name, COALESCE(n.note, ''), COALESCE(n.updated_at, 0)
		FROM contacts c
		JOIN contact_tags t ON t.contact_id = c.id AND t.tag = ?
		LEFT JOIN contact_notes n ON n.contact_id = c.id
		ORDER BY c.name, c.id
		LIMIT ?`, tag.String(), clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ContactProfile{}
	for rows.Next() {
		var p ContactProfile
		if err = rows.Scan(&p.ID, &p.Name, &p.Note, &p.NoteUpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = s.attachContactTags(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) attachContactTags(ctx context.Context, profiles []ContactProfile) error {
	if len(profiles) == 0 {
		return nil
	}
	args := make([]any, len(profiles))
	index := make(map[string]int, len(profiles))
	for i, p := range profiles {
		args[i] = p.ID
		index[p.ID] = i
		profiles[i].Tags = []ContactTagRecord{}
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT contact_id, tag, source, created_at FROM contact_tags
		WHERE contact_id IN (`+placeholders(len(args))+`)
		ORDER BY tag`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var contactID string
		var tag, source string
		var created int64
		if err = rows.Scan(&contactID, &tag, &source, &created); err != nil {
			return err
		}
		i, ok := index[contactID]
		if !ok {
			continue
		}
		rec, err := tagRecord(tag, source, created)
		if err != nil {
			return err
		}
		profiles[i].Tags = append(profiles[i].Tags, rec)
	}
	return rows.Err()
}

// ListTagSuggestions returns pending proposals, highest confidence first.
// contactID and rawTag are optional filters.
func (s *Store) ListTagSuggestions(ctx context.Context, contactID, rawTag string) ([]TagSuggestion, error) {
	where := []string{"status = ?"}
	args := []any{string(SuggestionPending)}
	contactID = s.CanonicalContactID(contactID)
	if contactID != "" {
		if err := s.requireContact(ctx, contactID); err != nil {
			return nil, err
		}
		where = append(where, "contact_id = ?")
		args = append(args, contactID)
	}
	if strings.TrimSpace(rawTag) != "" {
		tag, err := ParseContactTag(rawTag)
		if err != nil {
			return nil, err
		}
		where = append(where, "tag = ?")
		args = append(args, tag.String())
	}
	return s.querySuggestions(ctx, `SELECT id, contact_id, tag, reason, confidence, status
		FROM contact_tag_suggestions WHERE `+strings.Join(where, " AND ")+`
		ORDER BY confidence DESC, id ASC`, args...)
}

// AcceptTagSuggestions marks each id accepted and ensures the tag exists.
// An existing tag keeps its source. A missing id fails the whole batch.
func (s *Store) AcceptTagSuggestions(ctx context.Context, ids []int64) ([]TagSuggestion, error) {
	return s.decideSuggestions(ctx, ids, SuggestionAccepted)
}

// RejectTagSuggestions marks each id rejected and removes a tag that was
// applied only because a suggestion was accepted. A manual tag stays.
func (s *Store) RejectTagSuggestions(ctx context.Context, ids []int64) ([]TagSuggestion, error) {
	return s.decideSuggestions(ctx, ids, SuggestionRejected)
}

func (s *Store) decideSuggestions(ctx context.Context, ids []int64, next SuggestionStatus) ([]TagSuggestion, error) {
	ids, err := normalizeSuggestionIDs(ids)
	if err != nil {
		return nil, err
	}
	switch next {
	case SuggestionAccepted, SuggestionRejected:
	case SuggestionPending:
		return nil, errors.New("cannot set a suggestion back to pending")
	default:
		return nil, fmt.Errorf("suggestion status %q", next)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	found, err := querySuggestions(ctx, tx, `
		SELECT id, contact_id, tag, reason, confidence, status
		FROM contact_tag_suggestions WHERE id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]TagSuggestion, len(found))
	for _, sug := range found {
		byID[sug.ID] = sug
	}
	for _, id := range ids {
		if _, ok := byID[id]; !ok {
			return nil, &MissingSuggestionError{ID: id}
		}
	}
	now := time.Now().UnixMilli()
	for _, id := range ids {
		sug := byID[id]
		switch next {
		case SuggestionAccepted:
			if _, err = tx.ExecContext(ctx, `UPDATE contact_tag_suggestions SET status = ? WHERE id = ?`, string(SuggestionAccepted), id); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO contact_tags (contact_id, tag, source, created_at)
				VALUES (?, ?, ?, ?)`, sug.ContactID, sug.Tag.String(), string(SourceSuggestedAccepted), now); err != nil {
				return nil, err
			}
		case SuggestionRejected:
			if _, err = tx.ExecContext(ctx, `UPDATE contact_tag_suggestions SET status = ? WHERE id = ?`, string(SuggestionRejected), id); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, `
				DELETE FROM contact_tags
				WHERE contact_id = ? AND tag = ? AND source = ?`,
				sug.ContactID, sug.Tag.String(), string(SourceSuggestedAccepted)); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("suggestion status %q", next)
		}
	}
	out, err := querySuggestions(ctx, tx, `
		SELECT id, contact_id, tag, reason, confidence, status
		FROM contact_tag_suggestions WHERE id IN (`+placeholders(len(ids))+`)
		ORDER BY id ASC`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeSuggestionIDs(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, errors.New("no suggestion ids")
	}
	if len(ids) > maxSuggestionBatch {
		return nil, fmt.Errorf("at most %d suggestion ids", maxSuggestionBatch)
	}
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			if id <= 0 {
				return nil, &MissingSuggestionError{ID: id}
			}
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func int64Args(ids []int64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *Store) querySuggestions(ctx context.Context, query string, args ...any) ([]TagSuggestion, error) {
	return querySuggestions(ctx, s.db, query, args...)
}

func querySuggestions(ctx context.Context, q queryer, query string, args ...any) ([]TagSuggestion, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TagSuggestion{}
	for rows.Next() {
		sug, err := scanSuggestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sug)
	}
	return out, rows.Err()
}

func scanSuggestion(sc scanner) (TagSuggestion, error) {
	var (
		sug    TagSuggestion
		tag    string
		status string
	)
	if err := sc.Scan(&sug.ID, &sug.ContactID, &tag, &sug.Reason, &sug.Confidence, &status); err != nil {
		return TagSuggestion{}, err
	}
	parsed, err := ParseContactTag(tag)
	if err != nil {
		return TagSuggestion{}, fmt.Errorf("stored suggestion tag %q: %w", tag, err)
	}
	sug.Tag = parsed
	sug.Status = SuggestionStatus(status)
	if !sug.Status.valid() {
		return TagSuggestion{}, fmt.Errorf("stored suggestion status %q", status)
	}
	return sug, nil
}
