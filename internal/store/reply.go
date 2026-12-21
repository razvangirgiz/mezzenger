package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

const (
	replyDefaultLimit = 20
	replyMaxLimit     = 40
)

// ReplyQuery selects the conversation a draft is grounded in.
// MessageID empty means the newest message from the other person.
// Limit is how many recent messages to include. Zero uses the default.
type ReplyQuery struct {
	ChatID    string
	MessageID string
	Limit     int
}

// ReplyFact is one fact the drafter may read. Text is the stored wording.
type ReplyFact struct {
	ID     int64
	Kind   string
	Text   string
	Status string
}

// ReplyPerson is the profile a drafter may use for one person.
// Facts are the open rows. NextSteps repeats the open next_step rows.
// Resolved is the recently closed rows. Nothing here is invented.
type ReplyPerson struct {
	ID             string
	Name           string
	Tags           []string
	Note           string
	Facts          []ReplyFact
	NextSteps      []ReplyFact
	Resolved       []ReplyFact
	LastIntent     string
	FactsTruncated bool
}

// ReplyBrief is the only archive data a reply draft may use.
// Target is the message the draft answers. Intent is the intent of the
// newest message from someone else in this chat, which may be a different
// message when MessageID pointed at an older one.
type ReplyBrief struct {
	ChatID         string
	Name           string
	Kind           string
	ContactID      string
	ContactMissing bool
	Person         *ReplyPerson
	Messages       []Message
	Truncated      bool
	NewerCount     int
	Target         *Message
	Intent         string
}

// MissingMessageError is returned when message id is not in the chat.
type MissingMessageError struct {
	ChatID    string
	MessageID string
}

func (e *MissingMessageError) Error() string {
	return fmt.Sprintf("message %q in chat %q not found", e.MessageID, e.ChatID)
}

func (e *MissingMessageError) Unwrap() error { return ErrNotFound }

// ReplyBrief reads one chat, its recent messages, and the other person's profile.
// It does not write. A missing chat or message is an error. A missing contact
// is reported on the brief so the messages can still be drafted from.
func (s *Store) ReplyBrief(ctx context.Context, q ReplyQuery) (ReplyBrief, error) {
	chatID := strings.TrimSpace(q.ChatID)
	messageID := strings.TrimSpace(q.MessageID)
	limit := clampReplyLimit(q.Limit)

	chat, err := s.Chat(ctx, chatID)
	if err != nil {
		return ReplyBrief{}, err
	}
	var specified *Message
	if messageID != "" {
		specified, err = s.Message(ctx, chatID, messageID)
		if errors.Is(err, ErrNotFound) {
			return ReplyBrief{}, &MissingMessageError{ChatID: chatID, MessageID: messageID}
		}
		if err != nil {
			return ReplyBrief{}, err
		}
	}
	inbound, err := s.latestInbound(ctx, chatID)
	if err != nil {
		return ReplyBrief{}, err
	}
	total, err := s.countMessages(ctx, chatID)
	if err != nil {
		return ReplyBrief{}, err
	}

	msgs, newer, err := s.replyMessages(ctx, chatID, messageID, specified, inbound, limit)
	if err != nil {
		return ReplyBrief{}, err
	}
	target := specified
	if target == nil {
		target = inbound
	}

	brief := ReplyBrief{
		ChatID:     chat.ID,
		Name:       chat.Name,
		Kind:       chat.Kind,
		Messages:   msgs,
		Truncated:  total > len(msgs),
		NewerCount: newer,
	}
	if inbound != nil {
		brief.Intent = inbound.Intent
	}
	if target != nil {
		cp := *target
		brief.Target = &cp
	}
	speaker := inbound
	if target != nil && !target.FromMe {
		speaker = target
	}
	contactID, found, err := s.replyContactID(ctx, chat, speaker)
	if err != nil {
		return ReplyBrief{}, err
	}
	brief.ContactID = contactID
	if contactID == "" {
		return brief, nil
	}
	if !found {
		brief.ContactMissing = true
		return brief, nil
	}
	profile, err := s.GetContactProfile(ctx, contactID)
	if errors.Is(err, ErrNotFound) {
		brief.ContactMissing = true
		return brief, nil
	}
	if err != nil {
		return ReplyBrief{}, err
	}
	person := replyPerson(profile)
	brief.Person = &person
	return brief, nil
}

func clampReplyLimit(n int) int {
	switch {
	case n <= 0:
		return replyDefaultLimit
	case n > replyMaxLimit:
		return replyMaxLimit
	default:
		return n
	}
}

func (s *Store) replyMessages(ctx context.Context, chatID, messageID string, specified, inbound *Message, limit int) ([]Message, int, error) {
	if messageID != "" {
		newest, err := s.Messages(ctx, MessageRange{ChatID: chatID, Limit: limit})
		if err != nil {
			return nil, 0, err
		}
		if messageListed(newest, messageID) {
			return newest, 0, nil
		}
		msgs, err := s.messagesThrough(ctx, chatID, *specified, limit)
		if err != nil {
			return nil, 0, err
		}
		newer, err := s.countNewer(ctx, chatID, specified.TS, specified.ID)
		return msgs, newer, err
	}
	msgs, err := s.Messages(ctx, MessageRange{ChatID: chatID, Limit: limit})
	if err != nil {
		return nil, 0, err
	}
	return withInbound(msgs, inbound, limit), 0, nil
}

func (s *Store) messagesThrough(ctx context.Context, chatID string, target Message, limit int) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+messageColumns+` FROM messages
		WHERE chat_id = ? AND (ts < ? OR (ts = ? AND id <= ?))
		ORDER BY ts DESC, id DESC
		LIMIT ?`, chatID, target.TS, target.TS, target.ID, limit)
	if err != nil {
		return nil, err
	}
	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	slices.Reverse(msgs)
	return msgs, nil
}

func (s *Store) latestInbound(ctx context.Context, chatID string) (*Message, error) {
	msg, err := scanMessage(s.db.QueryRowContext(ctx, `
		SELECT `+messageColumns+` FROM messages
		WHERE chat_id = ? AND from_me = 0 AND kind NOT IN ('system', 'unsent')
		ORDER BY ts DESC, id DESC
		LIMIT 1`, chatID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

func (s *Store) countMessages(ctx context.Context, chatID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE chat_id = ?`, chatID).Scan(&n)
	return n, err
}

func (s *Store) countNewer(ctx context.Context, chatID string, ts int64, id string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM messages
		WHERE chat_id = ? AND (ts > ? OR (ts = ? AND id > ?))`, chatID, ts, ts, id).Scan(&n)
	return n, err
}

// replyContactID picks the person a draft is about.
// A one-to-one chat uses its contact when that row exists, then the speaker,
// then a participant. A group uses only the speaker, never an arbitrary member.
// found is false when the id is the person we looked for and they have no row.
func (s *Store) replyContactID(ctx context.Context, chat *Chat, speaker *Message) (string, bool, error) {
	var candidates []string
	if chat.Kind == "individual" && chat.ID != "" {
		candidates = append(candidates, chat.ID)
	}
	if speaker != nil && !speaker.FromMe && speaker.SenderID != "" {
		candidates = append(candidates, speaker.SenderID)
	}
	if chat.Kind == "individual" {
		parts, err := s.ChatParticipants(ctx, chat.ID)
		if err != nil {
			return "", false, err
		}
		for _, part := range parts {
			if part.ID != "" {
				candidates = append(candidates, part.ID)
			}
		}
	}
	seen := map[string]bool{}
	var fallback string
	for _, id := range candidates {
		if seen[id] {
			continue
		}
		seen[id] = true
		if fallback == "" {
			fallback = id
		}
		err := s.requireContact(ctx, id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", false, err
		}
	}
	if fallback != "" {
		return fallback, false, nil
	}
	return "", false, nil
}

func replyPerson(profile PersonProfile) ReplyPerson {
	person := ReplyPerson{
		ID:             profile.ID,
		Name:           profile.Name,
		Tags:           make([]string, 0, len(profile.Tags)),
		Note:           profile.Note,
		Facts:          make([]ReplyFact, 0, len(profile.OpenFacts)),
		NextSteps:      []ReplyFact{},
		Resolved:       make([]ReplyFact, 0, len(profile.ResolvedFacts)),
		LastIntent:     profile.Signals.LastIntent,
		FactsTruncated: profile.FactsTruncated,
	}
	for _, tag := range profile.Tags {
		person.Tags = append(person.Tags, tag.Tag.String())
	}
	for _, fact := range profile.OpenFacts {
		item := replyFact(fact)
		person.Facts = append(person.Facts, item)
		if fact.Kind == FactNextStep {
			person.NextSteps = append(person.NextSteps, item)
		}
	}
	for _, fact := range profile.ResolvedFacts {
		person.Resolved = append(person.Resolved, replyFact(fact))
	}
	return person
}

func replyFact(fact ContactFact) ReplyFact {
	return ReplyFact{ID: fact.ID, Kind: string(fact.Kind), Text: fact.Text, Status: string(fact.Status)}
}

func messageListed(msgs []Message, id string) bool {
	for _, msg := range msgs {
		if msg.ID == id {
			return true
		}
	}
	return false
}

// withInbound keeps the newest page and the latest inbound message when that
// message is older than the page. The page stays at limit.
func withInbound(msgs []Message, inbound *Message, limit int) []Message {
	if inbound == nil || messageListed(msgs, inbound.ID) {
		return msgs
	}
	if limit < 1 {
		limit = 1
	}
	kept := msgs
	if len(kept) >= limit {
		if limit == 1 {
			kept = nil
		} else {
			kept = kept[len(kept)-(limit-1):]
		}
	}
	out := make([]Message, 0, len(kept)+1)
	out = append(out, *inbound)
	out = append(out, kept...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].TS != out[j].TS {
			return out[i].TS < out[j].TS
		}
		return out[i].ID < out[j].ID
	})
	return out
}
