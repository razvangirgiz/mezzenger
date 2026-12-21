package store

import (
	"context"
	"slices"
	"strings"
)

// ContactEvidence describes the actual source, independently of the direct
// chat a profile points at. A fact's text may differ from its source message.
type ContactEvidence struct {
	Kind            string `json:"kind"`
	Text            string `json:"text"`
	FactID          int64  `json:"fact_id,omitempty"`
	SourceChatID    string `json:"source_chat_id,omitempty"`
	SourceMessageID string `json:"source_message_id,omitempty"`
	SenderID        string `json:"sender_id,omitempty"`
	TS              int64  `json:"ts_ms,omitempty"`
}

// A mention is evidence about a named person's relation. It has no recipient
// fields: even a unique first name in the directory proves no identity.
type ContactMention struct {
	Name       string          `json:"name,omitempty"`
	Relation   string          `json:"relation"`
	AnchorID   string          `json:"anchor_contact_id"`
	AnchorName string          `json:"anchor_name"`
	Evidence   ContactEvidence `json:"evidence"`
}

type ContactMatch struct {
	Name          string          `json:"name"`
	ContactID     string          `json:"contact_id"`
	ChatID        string          `json:"chat_id,omitempty"`
	Kind          string          `json:"kind"`
	Tags          []string        `json:"tags,omitempty"`
	Note          string          `json:"note,omitempty"`
	Evidence      ContactEvidence `json:"evidence"`
	SearchChatIDs []string        `json:"search_chat_ids,omitempty"`
}

type ContactLookup struct {
	Matches  []ContactMatch   `json:"matches"`
	Mentions []ContactMention `json:"mentions,omitempty"`
	HasMore  bool             `json:"has_more"`
}

// LookupContacts is for discovery only. Do not feed description hits into
// chat, sender or recipient resolution.
func (s *Store) LookupContacts(ctx context.Context, name, kind, tag string, limit int) (ContactLookup, error) {
	out := ContactLookup{Matches: []ContactMatch{}}
	if name == "" && tag == "" {
		return out, ErrEmptyQuery
	}
	limit = clampLimit(limit)
	d, err := s.readDirectory(ctx)
	if err != nil {
		return out, err
	}
	contacts, evidence := d.named(name, kind, tag)
	notes := map[string]string{}
	query := d.parseContactQuery(name)
	// A bare word can be both a person's name and a role in a different
	// language. Prefer directory hits unless the query names a relative.
	descriptive := len(contacts) == 0 || (query.role != "" && len(query.terms.forms) != 0)
	if kind != "group" && (tag != "" || descriptive) {
		var extra []Contact
		extra, err = s.contactDescriptions(ctx, d, query, tag, evidence, notes, &out)
		if err != nil {
			return out, err
		}
		if descriptive {
			contacts = append(contacts, extra...)
		}
	}
	if len(contacts) > limit {
		out.HasMore = true
		contacts = contacts[:limit]
	}
	for _, c := range contacts {
		m := ContactMatch{Name: c.Name, ContactID: c.ID, ChatID: c.ChatID, Kind: c.Kind, Evidence: evidence[c.ID], SearchChatIDs: d.linked[c.ChatID]}
		if tag != "" {
			m.Tags = d.tags[c.ID]
			m.Note = notes[c.ID]
		}
		out.Matches = append(out.Matches, m)
	}
	if kind != "group" && tag == "" && len(query.anchors) > 0 {
		if err := s.relationMessages(ctx, d, query, &out, limit); err != nil {
			return ContactLookup{}, err
		}
	}
	// Prefer a name in a direct statement over newer, unnamed mentions.
	slices.SortStableFunc(out.Mentions, func(a, b ContactMention) int {
		if (a.Name == "") != (b.Name == "") {
			if a.Name == "" {
				return 1
			}
			return -1
		}
		return 0
	})
	if len(out.Mentions) > limit {
		out.Mentions = out.Mentions[:limit]
		out.HasMore = true
	}
	return out, nil
}

func (s *Store) contactDescriptions(ctx context.Context, d *contactDirectory, q contactQuery, tag string, evidence map[string]ContactEvidence, notes map[string]string, out *ContactLookup) ([]Contact, error) {
	// Resolve both parts of the source key, including the actual sender.
	// An absent or withdrawn source cannot justify exposing a derived fact.
	rows, err := s.db.QueryContext(ctx, `
		SELECT contact_id,note,0,'','','',updated_at FROM contact_notes
		UNION ALL
		SELECT f.contact_id,f.body,f.id,f.source_chat_id,f.source_message_id,
			COALESCE(m.sender_id,''),COALESCE(m.ts,f.updated_at)
		FROM contact_facts f
		LEFT JOIN messages m ON m.chat_id=f.source_chat_id AND m.id=f.source_message_id
		LEFT JOIN chats c ON c.id=f.source_chat_id
		WHERE f.status='open' AND (f.source_chat_id='' OR
			(c.id IS NOT NULL AND m.kind NOT IN ('unsent','system')))
		ORDER BY 7 DESC,3 DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var extra []Contact
	for rows.Next() {
		var id string
		var e ContactEvidence
		if err := rows.Scan(&id, &e.Text, &e.FactID, &e.SourceChatID, &e.SourceMessageID, &e.SenderID, &e.TS); err != nil {
			return nil, err
		}
		c, ok := d.people[id]
		if !ok || c.Kind != "contact" || d.hiddenChats[e.SourceChatID] || d.blocked[s.CanonicalContactID(e.SenderID)] ||
			(tag != "" && !slices.Contains(d.tags[id], tag)) {
			continue
		}
		e.Kind = "fact"
		if e.FactID == 0 {
			e.Kind = "note"
			notes[id] = e.Text
		}
		if q.role != "" && q.anchors[id] {
			if tag == "" {
				if m, ok := q.mention(c, e); ok {
					out.Mentions = append(out.Mentions, m)
				}
			}
			continue
		}
		if _, ok := evidence[id]; !ok && q.describes(e.Text) {
			evidence[id] = e
			extra = append(extra, c)
		}
	}
	sortContacts(extra)
	return extra, rows.Err()
}

func (s *Store) relationMessages(ctx context.Context, d *contactDirectory, q contactQuery, out *ContactLookup, limit int) error {
	var args []any
	for id := range q.anchors {
		for _, sender := range s.contactIDsFor(id) {
			args = append(args, sender)
		}
	}
	ids := placeholders(len(args))
	var tests []string
	for _, word := range relationWords(q.role) {
		tests = append(tests, "instr(m.text_folded,?)>0")
		args = append(args, word)
	}
	// Search only incoming statements by the matching people. Group
	// membership, a chat title or an outgoing possessive cannot name an author.
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.chat_id,m.id,m.sender_id,m.ts,m.text FROM messages m
		JOIN chats c ON c.id=m.chat_id
		WHERE m.sender_id IN (`+ids+`) AND m.from_me=0 AND m.kind NOT IN ('unsent','system')
			AND (`+strings.Join(tests, " OR ")+`)
		ORDER BY m.ts DESC,m.chat_id DESC,m.id DESC`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	named := 0
	for rows.Next() {
		e := ContactEvidence{Kind: "message"}
		if err := rows.Scan(&e.SourceChatID, &e.SourceMessageID, &e.SenderID, &e.TS, &e.Text); err != nil {
			return err
		}
		id := s.CanonicalContactID(e.SenderID)
		if d.hiddenChats[e.SourceChatID] || !q.anchors[id] {
			continue
		}
		if m, ok := q.mention(d.people[id], e); ok {
			if m.Name != "" {
				named++
			}
			if m.Name != "" || len(out.Mentions) <= limit {
				out.Mentions = append(out.Mentions, m)
			}
			if named > limit {
				break
			}
		}
	}
	return rows.Err()
}
