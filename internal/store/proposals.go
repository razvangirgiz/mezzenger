package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

// Fact proposals. New messages are read by local rules, never by a remote
// service, and what they find is stored as a proposal: something a person
// asked about, something I promised, or a next step. A proposal is not a fact
// until it is accepted, and accepting it goes through UpsertContactFact. A
// rejected proposal stays rejected, so the same message never proposes it
// again. Nothing here sends anything anywhere.

// ProposalStatus is where a fact proposal is in review.
type ProposalStatus string

const (
	ProposalPending  ProposalStatus = "pending"
	ProposalAccepted ProposalStatus = "accepted"
	ProposalRejected ProposalStatus = "rejected"
)

// FactProposal is one fact the rules found in a message.
type FactProposal struct {
	ID              int64
	ContactID       string
	Kind            FactKind
	Text            string
	Reason          string
	Confidence      float64
	Status          ProposalStatus
	SourceChatID    string
	SourceMessageID string
	SourceTS        int64
	FactID          int64
	CreatedAt       int64
	DecidedAt       int64
}

// MissingProposalError names a proposal id that is not stored.
type MissingProposalError struct{ ID int64 }

func (e *MissingProposalError) Error() string {
	return fmt.Sprintf("fact proposal %d: %v", e.ID, ErrNotFound)
}

func (e *MissingProposalError) Is(target error) bool { return target == ErrNotFound }

const maxProposalRunes = 240

func addFactProposals(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS contact_fact_proposals (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			contact_id        TEXT NOT NULL,
			kind              TEXT NOT NULL CHECK (kind IN ('asked_about', 'promised', 'next_step', 'detail')),
			body              TEXT NOT NULL CHECK (body != ''),
			reason            TEXT NOT NULL DEFAULT '',
			confidence        REAL NOT NULL DEFAULT 0,
			status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'accepted', 'rejected')),
			source_chat_id    TEXT NOT NULL DEFAULT '',
			source_message_id TEXT NOT NULL DEFAULT '',
			source_ts         INTEGER NOT NULL DEFAULT 0,
			fact_id           INTEGER NOT NULL DEFAULT 0,
			created_at        INTEGER NOT NULL,
			decided_at        INTEGER NOT NULL DEFAULT 0,
			UNIQUE (contact_id, kind, body)
		);
		CREATE INDEX IF NOT EXISTS contact_fact_proposals_pending ON contact_fact_proposals(status, contact_id, created_at);
	`)
	return err
}

// proposalCandidate is what the rules found before it is stored.
type proposalCandidate struct {
	kind       FactKind
	reason     string
	confidence float64
}

// Promise phrases are mine: what I said I would do for the other person.
var promisePhrases = []string{
	"i will", "i'll", "ill send", "we will", "we'll", "i promise", "i can send", "will send",
	"will let you know", "will get back", "i'll get back", "let you know",
	"o sa iti", "o sa va", "o sa te", "o sa trimit", "o sa vin", "o sa revin",
	"iti trimit", "va trimit", "iti spun", "va spun", "te anunt", "va anunt",
	"revin cu", "revin maine", "revin diseara", "voi trimite", "vom trimite", "iti promit",
}

// Next step phrases ask for something to happen next, from either side.
var nextStepPhrases = []string{
	"next step", "please send", "can you send", "could you send", "send me", "please fill",
	"fill in the form", "application form", "home check", "homecheck", "book the", "pay the",
	"deposit", "don't forget", "dont forget", "remember to", "need to", "needs to",
	"pasul urmator", "urmatorul pas", "trimite-mi", "trimiteti-mi", "trimite mi", "te rog trimite",
	"va rog trimiteti", "completeaza", "completati", "formularul", "avansul", "nu uita",
	"trebuie sa", "am nevoie de",
}

// questionStarts open a question without a question mark.
var questionStarts = []string{
	"how ", "when ", "where ", "what ", "which ", "who ", "can ", "could ", "is ", "are ", "do ", "does ", "will ",
	"cand ", "cum ", "unde ", "ce ", "cat ", "cate ", "cine ", "care ", "se poate", "puteti ", "poti ", "exista ",
}

// candidateFacts runs the rules over one message. fromMe is whether I wrote
// it. The rules are deliberately narrow: a proposal costs a review, so a
// message with nothing concrete proposes nothing.
func candidateFacts(text string, fromMe bool, label string) []proposalCandidate {
	trimmed := strings.TrimSpace(text)
	if utf8.RuneCountInString(trimmed) < 8 {
		return nil
	}
	if label == intent.Spam {
		return nil
	}
	folded := " " + strings.Join(strings.Fields(Fold(trimmed)), " ") + " "
	topical := label == intent.Adoption || label == intent.Price || label == intent.Transport || label == intent.Scheduling
	var out []proposalCandidate
	if !fromMe && isQuestion(folded, trimmed) && (topical || dogTopic(folded)) {
		reason := "question"
		if topical {
			reason = "question tagged " + label
		}
		out = append(out, proposalCandidate{kind: FactAskedAbout, reason: reason, confidence: confidenceFor(topical, 0.7, 0.55)})
	}
	if fromMe && containsAny(folded, promisePhrases) {
		out = append(out, proposalCandidate{kind: FactPromised, reason: "I said I would do it", confidence: 0.6})
	}
	if containsAny(folded, nextStepPhrases) {
		who := "they asked"
		if fromMe {
			who = "I asked"
		}
		out = append(out, proposalCandidate{kind: FactNextStep, reason: who + " for a next step", confidence: confidenceFor(topical, 0.6, 0.5)})
	}
	return out
}

func confidenceFor(strong bool, hi, lo float64) float64 {
	if strong {
		return hi
	}
	return lo
}

func isQuestion(folded, raw string) bool {
	if strings.Contains(raw, "?") {
		return true
	}
	start := strings.TrimLeft(folded, " ")
	for _, q := range questionStarts {
		if strings.HasPrefix(start, q) {
			return true
		}
	}
	return false
}

func dogTopic(folded string) bool {
	return containsAny(folded, []string{
		" dog", " puppy", " puppies", " pup ", " caine", " catel", " catei", " caini", " adopt",
		" transport", " vaccin", " vet", " passport", " pasaport", " rabies", " rabie", " microchip", " cip ",
	})
}

func containsAny(s string, phrases []string) bool {
	for _, p := range phrases {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

func proposalBody(text string) string {
	body := strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(body) > maxProposalRunes {
		r := []rune(body)
		body = strings.TrimSpace(string(r[:maxProposalRunes-1])) + "…"
	}
	return body
}

// ProposeFactsForMessage reads one stored message and stores what the rules
// find as pending proposals. An inbound message is about its sender. A
// message I wrote is about the other person in a one-to-one chat, and in a
// group it proposes nothing. It returns the new proposals only.
func (s *Store) ProposeFactsForMessage(ctx context.Context, chatID, messageID string) ([]FactProposal, error) {
	var (
		senderID, text, kind, label, chatKind string
		fromMe                                bool
		ts, threadKey                         int64
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT m.sender_id, m.from_me, m.ts, m.text, m.kind, m.intent, c.kind, c.fb_thread_key
		FROM messages m JOIN chats c ON c.id = m.chat_id
		WHERE m.chat_id = ? AND m.id = ?`, chatID, messageID).
		Scan(&senderID, &fromMe, &ts, &text, &kind, &label, &chatKind, &threadKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("message %q in chat %q: %w", messageID, chatID, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	if kind == "system" || strings.TrimSpace(text) == "" {
		return nil, nil
	}
	contactID := s.CanonicalContactID(senderID)
	if fromMe {
		if chatKind != "individual" {
			return nil, nil
		}
		contactID, err = s.otherParty(ctx, chatID, threadKey)
		if err != nil || contactID == "" {
			return nil, err
		}
	}
	if contactID == "" {
		return nil, nil
	}
	var exists int
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, contactID).Scan(&exists); err != nil || exists == 0 {
		return nil, err
	}
	cands := candidateFacts(text, fromMe, label)
	if len(cands) == 0 {
		return nil, nil
	}
	body := proposalBody(text)
	now := time.Now().UnixMilli()
	var out []FactProposal
	for _, c := range cands {
		var open int
		if err = s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM contact_facts WHERE contact_id = ? AND kind = ? AND body = ? AND status = 'open'`,
			contactID, string(c.kind), body).Scan(&open); err != nil {
			return nil, err
		}
		if open > 0 {
			continue
		}
		res, err := s.db.ExecContext(ctx, `
			INSERT OR IGNORE INTO contact_fact_proposals
				(contact_id, kind, body, reason, confidence, status, source_chat_id, source_message_id, source_ts, created_at)
			VALUES (?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?)`,
			contactID, string(c.kind), body, c.reason, c.confidence, chatID, messageID, ts, now)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		out = append(out, FactProposal{
			ID: id, ContactID: contactID, Kind: c.kind, Text: body, Reason: c.reason,
			Confidence: c.confidence, Status: ProposalPending, SourceChatID: chatID,
			SourceMessageID: messageID, SourceTS: ts, CreatedAt: now,
		})
	}
	return out, nil
}

// otherParty is the one person in a one-to-one chat who is not me.
func (s *Store) otherParty(ctx context.Context, chatID string, threadKey int64) (string, error) {
	if threadKey > 0 {
		id := "fbp:" + strconv.FormatInt(threadKey, 10)
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, id).Scan(&n); err != nil {
			return "", err
		}
		if n > 0 {
			return id, nil
		}
	}
	own, err := ownContactIDs(ctx, s.db)
	if err != nil {
		return "", err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT contact_id FROM chat_participants WHERE chat_id = ?
		UNION SELECT DISTINCT sender_id FROM messages WHERE chat_id = ? AND from_me = 0 AND sender_id != ''`, chatID, chatID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return "", err
		}
		id = s.CanonicalContactID(id)
		if own[id] || containsString(found, id) {
			continue
		}
		found = append(found, id)
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	if len(found) != 1 {
		return "", nil
	}
	return found[0], nil
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// AutoExtract is the hook the live client calls for each new message. It
// refreshes tag proposals for the sender and stores fact proposals. It
// writes proposals only, never tags or facts.
func (s *Store) AutoExtract(ctx context.Context, chatID, messageID string) (tags []TagSuggestion, facts []FactProposal, err error) {
	var senderID string
	var fromMe bool
	err = s.db.QueryRowContext(ctx, `SELECT sender_id, from_me FROM messages WHERE chat_id = ? AND id = ?`, chatID, messageID).Scan(&senderID, &fromMe)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, fmt.Errorf("message %q in chat %q: %w", messageID, chatID, ErrNotFound)
	}
	if err != nil {
		return nil, nil, err
	}
	if !fromMe && senderID != "" {
		if err = s.requireContact(ctx, s.CanonicalContactID(senderID)); err == nil {
			if tags, err = s.SuggestContactTags(ctx, senderID); err != nil {
				return nil, nil, fmt.Errorf("suggest tags: %w", err)
			}
		} else if !errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
	}
	facts, err = s.ProposeFactsForMessage(ctx, chatID, messageID)
	return tags, facts, err
}

// ProposeFactsForContact runs the rules over a person's recent messages, in
// their one-to-one chats and their own group messages, newest first.
func (s *Store) ProposeFactsForContact(ctx context.Context, contactID string, limit int) ([]FactProposal, error) {
	contactID = s.CanonicalContactID(contactID)
	if err := s.requireContact(ctx, contactID); err != nil {
		return nil, err
	}
	chats, err := s.contactChats(ctx, contactID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	recent, err := s.contactRecent(ctx, contactID, chats, limit)
	if err != nil {
		return nil, err
	}
	out := []FactProposal{}
	for _, m := range recent {
		found, err := s.ProposeFactsForMessage(ctx, m.ChatID, m.ID)
		if err != nil {
			return nil, err
		}
		for _, p := range found {
			if p.ContactID == contactID {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

const proposalColumns = `id, contact_id, kind, body, reason, confidence, status, source_chat_id, source_message_id, source_ts, fact_id, created_at, decided_at`

func scanProposal(sc scanner) (FactProposal, error) {
	var p FactProposal
	var kind, status string
	err := sc.Scan(&p.ID, &p.ContactID, &kind, &p.Text, &p.Reason, &p.Confidence, &status,
		&p.SourceChatID, &p.SourceMessageID, &p.SourceTS, &p.FactID, &p.CreatedAt, &p.DecidedAt)
	p.Kind = FactKind(kind)
	p.Status = ProposalStatus(status)
	return p, err
}

func (s *Store) queryProposals(ctx context.Context, q string, args ...any) ([]FactProposal, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FactProposal{}
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListFactProposals returns pending proposals, newest source first.
// contactID and kind are optional filters.
func (s *Store) ListFactProposals(ctx context.Context, contactID, kind string, limit int) ([]FactProposal, error) {
	where := []string{"status = 'pending'"}
	var args []any
	if strings.TrimSpace(contactID) != "" {
		contactID = s.CanonicalContactID(contactID)
		if err := s.requireContact(ctx, contactID); err != nil {
			return nil, err
		}
		where = append(where, "contact_id = ?")
		args = append(args, contactID)
	}
	if strings.TrimSpace(kind) != "" {
		k, err := ParseFactKind(kind)
		if err != nil {
			return nil, err
		}
		where = append(where, "kind = ?")
		args = append(args, string(k))
	}
	args = append(args, clampLimit(limit))
	return s.queryProposals(ctx, `SELECT `+proposalColumns+` FROM contact_fact_proposals
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY source_ts DESC, id DESC LIMIT ?`, args...)
}

func (s *Store) proposalsByID(ctx context.Context, ids []int64) (map[int64]FactProposal, error) {
	found, err := s.queryProposals(ctx, `SELECT `+proposalColumns+` FROM contact_fact_proposals
		WHERE id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]FactProposal, len(found))
	for _, p := range found {
		out[p.ID] = p
	}
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			return nil, &MissingProposalError{ID: id}
		}
	}
	return out, nil
}

// AcceptFactProposals records each proposal as a fact through
// UpsertContactFact and marks it accepted. Accepting it again returns the
// same fact. A missing id fails before anything is written.
func (s *Store) AcceptFactProposals(ctx context.Context, ids []int64) ([]FactProposal, error) {
	ids, err := normalizeSuggestionIDs(ids)
	if err != nil {
		return nil, err
	}
	byID, err := s.proposalsByID(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]FactProposal, 0, len(ids))
	for _, id := range ids {
		p := byID[id]
		if p.Status == ProposalAccepted {
			out = append(out, p)
			continue
		}
		in := FactInput{ContactID: p.ContactID, Kind: string(p.Kind), Text: p.Text}
		if p.SourceChatID != "" && p.SourceMessageID != "" {
			if err := s.requireSourceMessage(ctx, p.SourceChatID, p.SourceMessageID); err == nil {
				in.SourceChatID, in.SourceMessageID = p.SourceChatID, p.SourceMessageID
			}
		}
		res, err := s.UpsertContactFact(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("accept proposal %d: %w", id, err)
		}
		now := time.Now().UnixMilli()
		if _, err = s.db.ExecContext(ctx, `
			UPDATE contact_fact_proposals SET status = 'accepted', fact_id = ?, decided_at = ? WHERE id = ?`,
			res.Fact.ID, now, id); err != nil {
			return nil, err
		}
		p.Status, p.FactID, p.DecidedAt = ProposalAccepted, res.Fact.ID, now
		out = append(out, p)
	}
	return out, nil
}

// RejectFactProposals marks each proposal rejected. A fact that was already
// accepted from it stays; resolve or edit it as a fact.
func (s *Store) RejectFactProposals(ctx context.Context, ids []int64) ([]FactProposal, error) {
	ids, err := normalizeSuggestionIDs(ids)
	if err != nil {
		return nil, err
	}
	byID, err := s.proposalsByID(ctx, ids)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	out := make([]FactProposal, 0, len(ids))
	for _, id := range ids {
		p := byID[id]
		if p.Status == ProposalPending {
			if _, err = s.db.ExecContext(ctx, `
				UPDATE contact_fact_proposals SET status = 'rejected', decided_at = ? WHERE id = ? AND status = 'pending'`, now, id); err != nil {
				return nil, err
			}
			p.Status, p.DecidedAt = ProposalRejected, now
		}
		out = append(out, p)
	}
	return out, nil
}
