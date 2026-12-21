package store

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

// tagRule maps stored message intents and folded keywords to one contact tag.
// personal is absent on purpose: it is only set by hand.
type tagRule struct {
	tag     ContactTag
	intents []string
	words   []string
}

var tagRules = []tagRule{
	{tag: mustContactTag(TagAdoptator), intents: []string{intent.Adoption}, words: []string{"adopt", "adoptie", "dog", "caine", "puppy", "catel", "forever home", "home check"}},
	{tag: mustContactTag(TagBuyer), intents: []string{intent.Price}},
	{tag: mustContactTag(TagRescue), words: []string{"rescue", "shelter", "adapost", "salvat", "salvare", "foster"}},
	{tag: mustContactTag(TagTransport), intents: []string{intent.Transport}, words: []string{"transport", "duba", "ferry", "feribot", "pickup", "pick up", "pet passport", "pasaport"}},
	{tag: mustContactTag(TagFurnizor), words: []string{"furnizor"}},
}

func mustContactTag(raw string) ContactTag {
	tag, err := ParseContactTag(raw)
	if err != nil {
		panic(err)
	}
	return tag
}

type tagEvidence struct {
	intentHits int
	intentName string
	words      []string
	wordHits   int
	groups     []string
}

func (e tagEvidence) empty() bool {
	return e.intentHits == 0 && len(e.words) == 0 && len(e.groups) == 0
}

func (e tagEvidence) reason() string {
	var parts []string
	if e.intentHits > 0 {
		parts = append(parts, fmt.Sprintf("%d %s tagged %s", e.intentHits, plural(e.intentHits, "message", "messages"), e.intentName))
	}
	if len(e.words) > 0 {
		parts = append(parts, "mentions "+strings.Join(e.words, ", "))
	}
	if len(e.groups) > 0 {
		parts = append(parts, "member of "+strings.Join(e.groups, ", "))
	}
	return strings.Join(parts, "; ")
}

func (e tagEvidence) confidence() float64 {
	score := 0.0
	if e.intentHits > 0 {
		score += 0.60
	}
	if len(e.words) > 0 {
		score += 0.25
	}
	if e.intentHits >= 2 || e.wordHits >= 2 {
		score += 0.10
	}
	if len(e.groups) > 0 {
		score += 0.20
	}
	if score > 0.95 {
		return 0.95
	}
	return score
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

type sentMessage struct {
	sender string
	text   string
	intent string
}

// SuggestContactTags scans messages and group membership and stores proposals.
// An empty contactID scans every contact. adoption_request proposes adoptator.
// price_question proposes buyer. transport proposes transport. A scheduling
// message does not propose a tag. Spam messages are not evidence. Accepted and rejected proposals are left
// alone. A pending proposal whose evidence is gone is removed. Nothing here
// writes a contact tag, and personal is not a rule.
func (s *Store) SuggestContactTags(ctx context.Context, contactID string) ([]TagSuggestion, error) {
	contactID = s.CanonicalContactID(contactID)
	if contactID != "" {
		if err := s.requireContact(ctx, contactID); err != nil {
			return nil, err
		}
	}
	contacts, err := s.suggestionContactIDs(ctx, contactID)
	if err != nil {
		return nil, err
	}
	messages, err := s.suggestionMessages(ctx, contactID)
	if err != nil {
		return nil, err
	}
	groups, err := s.suggestionGroups(ctx, contactID)
	if err != nil {
		return nil, err
	}
	have, err := s.tagsByContact(ctx, contactID)
	if err != nil {
		return nil, err
	}
	existing, err := s.suggestionsByContact(ctx, contactID)
	if err != nil {
		return nil, err
	}
	evidence := collectEvidence(messages, groups)
	return s.reconcileSuggestions(ctx, contacts, evidence, have, existing)
}

func (s *Store) suggestionContactIDs(ctx context.Context, contactID string) ([]string, error) {
	q := `SELECT id FROM contacts`
	var args []any
	if contactID != "" {
		q += ` WHERE id = ?`
		args = append(args, contactID)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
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

func (s *Store) suggestionMessages(ctx context.Context, contactID string) ([]sentMessage, error) {
	q := `SELECT sender_id, text, intent FROM messages WHERE from_me = 0 AND sender_id != ''`
	var args []any
	if contactID != "" {
		q += ` AND sender_id = ?`
		args = append(args, contactID)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sentMessage
	for rows.Next() {
		var m sentMessage
		if err = rows.Scan(&m.sender, &m.text, &m.intent); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) suggestionGroups(ctx context.Context, contactID string) (map[string][]string, error) {
	q := `
		SELECT cp.contact_id, c.name
		FROM chat_participants cp
		JOIN chats c ON c.id = cp.chat_id AND c.kind = 'group'
		WHERE c.name != ''`
	var args []any
	if contactID != "" {
		q += ` AND cp.contact_id = ?`
		args = append(args, contactID)
	}
	q += `
		UNION
		SELECT gm.contact_id, c.name
		FROM group_members gm
		JOIN chats c ON c.id = gm.chat_id AND c.kind = 'group'
		WHERE c.name != ''`
	if contactID != "" {
		q += ` AND gm.contact_id = ?`
		args = append(args, contactID)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	seen := map[string]map[string]bool{}
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if seen[id] == nil {
			seen[id] = map[string]bool{}
		}
		if seen[id][name] {
			continue
		}
		seen[id][name] = true
		out[id] = append(out[id], name)
	}
	return out, rows.Err()
}

func (s *Store) tagsByContact(ctx context.Context, contactID string) (map[string]map[string]bool, error) {
	q := `SELECT contact_id, tag FROM contact_tags`
	var args []any
	if contactID != "" {
		q += ` WHERE contact_id = ?`
		args = append(args, contactID)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var id, tag string
		if err = rows.Scan(&id, &tag); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[string]bool{}
		}
		out[id][tag] = true
	}
	return out, rows.Err()
}

func (s *Store) suggestionsByContact(ctx context.Context, contactID string) (map[string]map[string]TagSuggestion, error) {
	q := `SELECT id, contact_id, tag, reason, confidence, status FROM contact_tag_suggestions`
	var args []any
	if contactID != "" {
		q += ` WHERE contact_id = ?`
		args = append(args, contactID)
	}
	found, err := s.querySuggestions(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]TagSuggestion{}
	for _, sug := range found {
		if out[sug.ContactID] == nil {
			out[sug.ContactID] = map[string]TagSuggestion{}
		}
		out[sug.ContactID][sug.Tag.String()] = sug
	}
	return out, nil
}

func collectEvidence(messages []sentMessage, groups map[string][]string) map[string]map[string]tagEvidence {
	out := map[string]map[string]tagEvidence{}
	bySender := map[string][]sentMessage{}
	for _, m := range messages {
		bySender[m.sender] = append(bySender[m.sender], m)
	}
	seen := map[string]bool{}
	for id := range bySender {
		seen[id] = true
	}
	for id := range groups {
		seen[id] = true
	}
	for id := range seen {
		for _, rule := range tagRules {
			ev := evidenceFor(rule, bySender[id], groups[id])
			if ev.empty() {
				continue
			}
			if out[id] == nil {
				out[id] = map[string]tagEvidence{}
			}
			out[id][rule.tag.String()] = ev
		}
	}
	return out
}

func evidenceFor(rule tagRule, messages []sentMessage, groups []string) tagEvidence {
	var ev tagEvidence
	words := map[string]bool{}
	for _, m := range messages {
		// A scam that mentions a price or a dog stays spam. It does not
		// propose buyer or adoptator.
		if m.intent == intent.Spam {
			continue
		}
		hitWord := false
		folded := Fold(m.text)
		for _, word := range rule.words {
			if strings.Contains(folded, word) {
				words[word] = true
				hitWord = true
			}
		}
		if hitWord {
			ev.wordHits++
		}
		for _, label := range rule.intents {
			if m.intent == label {
				ev.intentHits++
				ev.intentName = label
				break
			}
		}
	}
	for word := range words {
		ev.words = append(ev.words, word)
	}
	sort.Strings(ev.words)
	seenGroup := map[string]bool{}
	for _, name := range groups {
		folded := Fold(name)
		matched := false
		for _, word := range rule.words {
			if strings.Contains(folded, word) {
				matched = true
				break
			}
		}
		if !matched || seenGroup[name] {
			continue
		}
		seenGroup[name] = true
		ev.groups = append(ev.groups, name)
	}
	sort.Strings(ev.groups)
	return ev
}

func (s *Store) reconcileSuggestions(ctx context.Context, contacts []string, evidence map[string]map[string]tagEvidence, have map[string]map[string]bool, existing map[string]map[string]TagSuggestion) ([]TagSuggestion, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, contactID := range contacts {
		ev := evidence[contactID]
		for tag, item := range ev {
			sug, sugOK := existing[contactID][tag]
			tagged := have[contactID][tag]
			switch {
			case tagged && sugOK && sug.Status == SuggestionPending:
				if _, err = tx.ExecContext(ctx, `UPDATE contact_tag_suggestions SET status = ? WHERE id = ? AND status = ?`,
					string(SuggestionAccepted), sug.ID, string(SuggestionPending)); err != nil {
					return nil, err
				}
			case tagged:
				// The tag is already on the person. Leave an accepted or rejected row alone.
			case sugOK && (sug.Status == SuggestionAccepted || sug.Status == SuggestionRejected):
				// A previous decision stands, even when the evidence is still there.
			case sugOK && sug.Status == SuggestionPending:
				if _, err = tx.ExecContext(ctx, `UPDATE contact_tag_suggestions SET reason = ?, confidence = ? WHERE id = ? AND status = ?`,
					item.reason(), item.confidence(), sug.ID, string(SuggestionPending)); err != nil {
					return nil, err
				}
			case !sugOK:
				if _, err = tx.ExecContext(ctx, `
					INSERT INTO contact_tag_suggestions (contact_id, tag, reason, confidence, status)
					VALUES (?, ?, ?, ?, ?)
					ON CONFLICT(contact_id, tag) DO UPDATE SET
						reason = excluded.reason,
						confidence = excluded.confidence
					WHERE contact_tag_suggestions.status = ?`,
					contactID, tag, item.reason(), item.confidence(), string(SuggestionPending), string(SuggestionPending)); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("suggestion status %q", sug.Status)
			}
		}
		for tag, sug := range existing[contactID] {
			if _, still := ev[tag]; still || sug.Status != SuggestionPending {
				continue
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM contact_tag_suggestions WHERE id = ? AND status = ?`, sug.ID, string(SuggestionPending)); err != nil {
				return nil, err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if len(contacts) == 1 {
		return s.ListTagSuggestions(ctx, contacts[0], "")
	}
	return s.ListTagSuggestions(ctx, "", "")
}
