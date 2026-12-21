package store

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

const (
	triageScopeRecent = "recent"
	triageScopeUnread = "unread"
	triageDefault     = 50
	triageMax         = 100
)

// TriageQuery selects the conversations triage reads. Scope is recent or
// unread. An empty scope is recent. Limit defaults to 50 and stops at 100.
type TriageQuery struct {
	Scope string
	Limit int
}

// TriageIntentCount is how many inbound messages in the scan carry one intent.
type TriageIntentCount struct {
	Intent string
	Count  int
}

// TriageChat is one scanned conversation and the intent that dominates the
// messages other people sent in it.
type TriageChat struct {
	ID     string
	Name   string
	Kind   string
	Intent string
}

// TriageContact is the same rollup for one person across the scanned chats.
// Signal is an intent label. It is not a tag.
type TriageContact struct {
	ContactID string
	Signal    string
}

// TriageResult is one inbox pass. Suggestions are pending proposals from
// SuggestContactTags. Nothing in the result is a contact tag.
type TriageResult struct {
	Scope       string
	Classified  int
	Intents     []TriageIntentCount
	Chats       []TriageChat
	Contacts    []TriageContact
	Suggestions []TagSuggestion
}

// TriageInbox labels messages that have no intent yet, rolls each scanned
// conversation up to the people who wrote in it, and refreshes tag proposals
// for those people. It uses the store classifier and SuggestContactTags.
// A second call with no new messages changes no proposal. It does not send
// and it does not write a contact tag.
func (s *Store) TriageInbox(ctx context.Context, q TriageQuery) (TriageResult, error) {
	scope, err := normalizeTriageScope(q.Scope)
	if err != nil {
		return TriageResult{}, err
	}
	limit := triageLimit(q.Limit)
	filter := "all"
	if scope == triageScopeUnread {
		filter = "unread"
	}
	chats, err := s.QueryChats(ctx, ChatQuery{Filter: filter, Limit: limit})
	if err != nil {
		return TriageResult{}, fmt.Errorf("read conversations: %w", err)
	}
	out := TriageResult{
		Scope:       scope,
		Intents:     []TriageIntentCount{},
		Chats:       []TriageChat{},
		Contacts:    []TriageContact{},
		Suggestions: []TagSuggestion{},
	}
	if len(chats) == 0 {
		return out, nil
	}
	ids := make([]string, len(chats))
	for i, chat := range chats {
		ids[i] = chat.ID
	}
	classified, err := s.ensureIntents(ctx, ids)
	if err != nil {
		return TriageResult{}, err
	}
	out.Classified = classified
	inbound, err := s.triageInbound(ctx, ids)
	if err != nil {
		return TriageResult{}, err
	}
	byChat := map[string]map[string]int{}
	byContact := map[string]map[string]int{}
	var senders []string
	seenSender := map[string]bool{}
	for _, m := range inbound {
		if byChat[m.chatID] == nil {
			byChat[m.chatID] = map[string]int{}
		}
		byChat[m.chatID][m.intent]++
		if m.sender == "" {
			continue
		}
		if byContact[m.sender] == nil {
			byContact[m.sender] = map[string]int{}
		}
		byContact[m.sender][m.intent]++
		if !seenSender[m.sender] {
			seenSender[m.sender] = true
			senders = append(senders, m.sender)
		}
	}
	totals := map[string]int{}
	for _, chat := range chats {
		label := dominantIntent(byChat[chat.ID])
		out.Chats = append(out.Chats, TriageChat{
			ID: chat.ID, Name: chat.Name, Kind: chat.Kind, Intent: label,
		})
		for intentLabel, n := range byChat[chat.ID] {
			totals[intentLabel] += n
		}
	}
	for _, label := range intent.All() {
		if totals[label] == 0 {
			continue
		}
		out.Intents = append(out.Intents, TriageIntentCount{Intent: label, Count: totals[label]})
	}
	known, err := s.existingContactIDs(ctx, senders)
	if err != nil {
		return TriageResult{}, err
	}
	suggested := map[string]bool{}
	for _, id := range known {
		found, err := s.SuggestContactTags(ctx, id)
		if err != nil {
			return TriageResult{}, fmt.Errorf("suggest tags for %s: %w", id, err)
		}
		if len(found) > 0 {
			suggested[id] = true
			out.Suggestions = append(out.Suggestions, found...)
		}
	}
	sort.Slice(out.Suggestions, func(i, j int) bool {
		if out.Suggestions[i].Confidence != out.Suggestions[j].Confidence {
			return out.Suggestions[i].Confidence > out.Suggestions[j].Confidence
		}
		return out.Suggestions[i].ID < out.Suggestions[j].ID
	})
	for _, id := range known {
		signal := dominantIntent(byContact[id])
		if signal == "" || (signal == intent.Other && !suggested[id]) {
			continue
		}
		out.Contacts = append(out.Contacts, TriageContact{ContactID: id, Signal: signal})
	}
	return out, nil
}

func normalizeTriageScope(scope string) (string, error) {
	scope = strings.ToLower(strings.TrimSpace(scope))
	switch scope {
	case "", triageScopeRecent:
		return triageScopeRecent, nil
	case triageScopeUnread:
		return triageScopeUnread, nil
	default:
		return "", fmt.Errorf("scope %q: use recent or unread", scope)
	}
}

func triageLimit(n int) int {
	switch {
	case n <= 0:
		return triageDefault
	case n > triageMax:
		return triageMax
	default:
		return n
	}
}

// dominantIntent picks the inbound label with the most messages. A tie goes
// to the earlier label in the classifier order, so spam beats a price
// question when the counts are equal.
func dominantIntent(counts map[string]int) string {
	best := ""
	bestN := 0
	for _, label := range intent.All() {
		n := counts[label]
		if n > bestN {
			best = label
			bestN = n
		}
	}
	return best
}

type triageMessage struct {
	chatID string
	sender string
	intent string
}

func (s *Store) triageInbound(ctx context.Context, chatIDs []string) ([]triageMessage, error) {
	if len(chatIDs) == 0 {
		return nil, nil
	}
	args := make([]any, len(chatIDs))
	for i, id := range chatIDs {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat_id, sender_id, intent FROM messages
		WHERE from_me = 0 AND chat_id IN (`+placeholders(len(chatIDs))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []triageMessage
	for rows.Next() {
		var m triageMessage
		if err = rows.Scan(&m.chatID, &m.sender, &m.intent); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) existingContactIDs(ctx context.Context, ids []string) ([]string, error) {
	ids = uniqueNonEmpty(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM contacts WHERE id IN (`+placeholders(len(ids))+`) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ensureIntents fills messages whose intent is blank, using the store
// classifier. Messages that already have a label are left alone, so a second
// pass classifies nothing.
func (s *Store) ensureIntents(ctx context.Context, chatIDs []string) (int, error) {
	if len(chatIDs) == 0 {
		return 0, nil
	}
	const batch = 500
	var last int64
	total := 0
	for {
		args := make([]any, 0, len(chatIDs)+2)
		for _, id := range chatIDs {
			args = append(args, id)
		}
		args = append(args, last, batch)
		rows, err := s.db.QueryContext(ctx, `
			SELECT rowid, text FROM messages
			WHERE intent = '' AND chat_id IN (`+placeholders(len(chatIDs))+`) AND rowid > ?
			ORDER BY rowid LIMIT ?`, args...)
		if err != nil {
			return 0, fmt.Errorf("read unlabeled messages: %w", err)
		}
		type row struct {
			id     int64
			intent string
		}
		var todo []row
		for rows.Next() {
			var item row
			var text string
			if err = rows.Scan(&item.id, &text); err != nil {
				rows.Close()
				return 0, err
			}
			item.intent = s.messageIntent(text)
			todo = append(todo, item)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return 0, err
		}
		rows.Close()
		if len(todo) == 0 {
			return total, nil
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}
		stmt, err := tx.PrepareContext(ctx, `UPDATE messages SET intent = ? WHERE rowid = ? AND intent = ''`)
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		for _, item := range todo {
			res, err := stmt.ExecContext(ctx, item.intent, item.id)
			if err != nil {
				stmt.Close()
				tx.Rollback()
				return 0, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				stmt.Close()
				tx.Rollback()
				return 0, err
			}
			total += int(n)
		}
		stmt.Close()
		if err = tx.Commit(); err != nil {
			return 0, err
		}
		last = todo[len(todo)-1].id
	}
}
