package store

import (
	"context"
	"sort"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

// ParticipantStat is how many messages one person sent in a summary window.
type ParticipantStat struct {
	ID       string
	Name     string
	FromMe   bool
	Messages int
}

// IntentCount is how many messages in the window carry one intent.
type IntentCount struct {
	Intent   string
	Messages int
}

// ChatSummary is a deterministic extract of one conversation. It is the input
// a caller can turn into prose. This process does not write the prose itself.
type ChatSummary struct {
	Chat         Chat
	MessageCount int
	FromMe       int
	FromOthers   int
	OldestTS     int64
	NewestTS     int64
	Participants []ParticipantStat
	Intents      []IntentCount
	Labels       []string
	Recent       []Message
}

// SummaryQuery selects the window SummarizeChat reads.
// Since is inclusive. Limit is how many of the newest messages to return.
type SummaryQuery struct {
	ChatID string
	Since  int64
	Limit  int
}

// SummarizeChat counts messages and participants in a window and returns the
// newest messages in that window, oldest first.
func (s *Store) SummarizeChat(ctx context.Context, q SummaryQuery) (*ChatSummary, error) {
	chat, err := s.Chat(ctx, q.ChatID)
	if err != nil {
		return nil, err
	}
	out := &ChatSummary{Chat: *chat}
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*),
			COALESCE(SUM(from_me), 0),
			COALESCE(MIN(ts), 0),
			COALESCE(MAX(ts), 0)
		FROM messages
		WHERE chat_id = ? AND (? = 0 OR ts >= ?)`, q.ChatID, q.Since, q.Since).Scan(
		&out.MessageCount, &out.FromMe, &out.OldestTS, &out.NewestTS)
	if err != nil {
		return nil, err
	}
	out.FromOthers = out.MessageCount - out.FromMe
	out.Intents, err = s.summaryIntents(ctx, q)
	if err != nil {
		return nil, err
	}
	out.Labels, err = s.ChatLabels(ctx, q.ChatID)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT sender_id, MAX(from_me), COUNT(*)
		FROM messages
		WHERE chat_id = ? AND (? = 0 OR ts >= ?)
		GROUP BY sender_id
		ORDER BY COUNT(*) DESC, sender_id ASC`, q.ChatID, q.Since, q.Since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var ids []string
	for rows.Next() {
		var p ParticipantStat
		var fromMe int
		if err = rows.Scan(&p.ID, &fromMe, &p.Messages); err != nil {
			return nil, err
		}
		p.FromMe = fromMe != 0
		out.Participants = append(out.Participants, p)
		seen[p.ID] = true
		ids = append(ids, p.ID)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}

	linked, err := s.ChatParticipants(ctx, q.ChatID)
	if err != nil {
		return nil, err
	}
	var quiet []ParticipantStat
	for _, p := range linked {
		if p.ID == "" || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		quiet = append(quiet, ParticipantStat{ID: p.ID, Name: p.Name})
		ids = append(ids, p.ID)
	}
	sort.SliceStable(quiet, func(i, j int) bool {
		if quiet[i].Name != quiet[j].Name {
			return quiet[i].Name < quiet[j].Name
		}
		return quiet[i].ID < quiet[j].ID
	})
	out.Participants = append(out.Participants, quiet...)

	names, err := s.ContactNames(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out.Participants {
		if out.Participants[i].Name == "" {
			out.Participants[i].Name = names[out.Participants[i].ID]
		}
	}

	out.Recent, err = s.Messages(ctx, MessageRange{
		ChatID: q.ChatID,
		Since:  q.Since,
		Limit:  q.Limit,
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) summaryIntents(ctx context.Context, q SummaryQuery) ([]IntentCount, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT intent, COUNT(*)
		FROM messages
		WHERE chat_id = ? AND (? = 0 OR ts >= ?)
		GROUP BY intent`, q.ChatID, q.Since, q.Since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var label string
		var n int
		if err = rows.Scan(&label, &n); err != nil {
			return nil, err
		}
		if label == "" {
			label = intent.Other
		}
		counts[label] += n
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return orderedIntents(counts), nil
}

func orderedIntents(counts map[string]int) []IntentCount {
	if len(counts) == 0 {
		return nil
	}
	var out []IntentCount
	seen := map[string]bool{}
	for _, label := range intent.All() {
		n := counts[label]
		if n == 0 {
			continue
		}
		out = append(out, IntentCount{Intent: label, Messages: n})
		seen[label] = true
	}
	var extra []string
	for label, n := range counts {
		if n > 0 && !seen[label] {
			extra = append(extra, label)
		}
	}
	sort.Strings(extra)
	for _, label := range extra {
		out = append(out, IntentCount{Intent: label, Messages: counts[label]})
	}
	return out
}
