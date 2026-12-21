package store

import (
	"context"
	"database/sql"
	"strings"
)

// DigestChat is one conversation in the unread digest: the chat, its unread
// count, and the newest message when it has one.
type DigestChat struct {
	Chat
	Latest *Message
}

// DigestQuery selects a digest page. ContactTag, when set, keeps chats that
// involve a person who has that tag.
type DigestQuery struct {
	ContactTag string
	Limit      int
}

// DigestPage is one digest page. The matching counts are set only when a
// contact tag filter is in use. Without a filter they stay zero and the caller
// uses the archive totals.
type DigestPage struct {
	Items                  []DigestChat
	MatchingChats          int
	MatchingMessages       int
	MatchingUnreadChats    int
	MatchingUnreadMessages int
}

// Digest returns every chat, newest activity first, with the unread count and
// the latest message. A chat with nothing unread is included. limit is clamped
// the same way as the other list calls.
func (s *Store) Digest(ctx context.Context, limit int) ([]DigestChat, error) {
	page, err := s.QueryDigest(ctx, DigestQuery{Limit: limit})
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

// QueryDigest is Digest with an optional contact tag filter.
func (s *Store) QueryDigest(ctx context.Context, q DigestQuery) (DigestPage, error) {
	query := `
		SELECT c.id, c.fb_thread_key, c.kind, c.encrypted,
			COALESCE(NULLIF(c.name, ''), ct.name, ''),
			MAX(c.last_activity, COALESCE(m.ts, 0)), c.last_read,
			(SELECT COUNT(*) FROM messages u WHERE u.chat_id = c.id AND u.from_me = 0 AND u.ts > c.last_read AND u.kind != 'system'),
			m.id, m.sender_id, m.from_me, m.ts, m.text, m.kind, m.intent
		FROM chats c
		LEFT JOIN contacts ct ON ct.id = c.id
		LEFT JOIN messages m ON m.rowid = (
			SELECT rowid FROM messages WHERE chat_id = c.id ORDER BY ts DESC, id DESC LIMIT 1)`
	var args []any
	tag := strings.TrimSpace(q.ContactTag)
	if tag != "" {
		parsed, err := ParseContactTag(tag)
		if err != nil {
			return DigestPage{}, err
		}
		tag = parsed.String()
		query += ` WHERE ` + chatHasTaggedContact
		args = append(args, tag)
	}
	query += `
		ORDER BY MAX(c.last_activity, COALESCE(m.ts, 0)) DESC, c.id ASC
		LIMIT ?`
	args = append(args, clampLimit(q.Limit))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return DigestPage{}, err
	}
	defer rows.Close()
	page := DigestPage{Items: []DigestChat{}}
	for rows.Next() {
		var (
			c        DigestChat
			latestID sql.NullString
			sender   sql.NullString
			fromMe   sql.NullBool
			ts       sql.NullInt64
			text     sql.NullString
			kind     sql.NullString
			label    sql.NullString
		)
		if err = rows.Scan(&c.ID, &c.FBThreadKey, &c.Kind, &c.Encrypted, &c.Name,
			&c.LastActivity, &c.LastRead, &c.UnreadMessages,
			&latestID, &sender, &fromMe, &ts, &text, &kind, &label); err != nil {
			return DigestPage{}, err
		}
		if latestID.Valid {
			c.Latest = &Message{
				ChatID:   c.ID,
				ID:       latestID.String,
				SenderID: sender.String,
				FromMe:   fromMe.Bool,
				TS:       ts.Int64,
				Text:     text.String,
				Kind:     kind.String,
				Intent:   label.String,
			}
		}
		page.Items = append(page.Items, c)
	}
	if err = rows.Err(); err != nil {
		return DigestPage{}, err
	}
	if err = attachDigestLabels(ctx, s, page.Items); err != nil {
		return DigestPage{}, err
	}
	if tag != "" {
		if err = s.db.QueryRowContext(ctx, `
			SELECT COUNT(*),
				COALESCE(SUM(msgs), 0),
				COALESCE(SUM(CASE WHEN unread > 0 THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(unread), 0)
			FROM (
				SELECT
					(SELECT COUNT(*) FROM messages u WHERE u.chat_id = c.id) AS msgs,
					(SELECT COUNT(*) FROM messages u WHERE u.chat_id = c.id AND u.from_me = 0 AND u.ts > c.last_read AND u.kind != 'system') AS unread
				FROM chats c
				WHERE `+chatHasTaggedContact+`
			)`, tag).Scan(&page.MatchingChats, &page.MatchingMessages, &page.MatchingUnreadChats, &page.MatchingUnreadMessages); err != nil {
			return DigestPage{}, err
		}
	}
	return page, nil
}

func attachDigestLabels(ctx context.Context, s *Store, items []DigestChat) error {
	if len(items) == 0 {
		return nil
	}
	chats := make([]Chat, len(items))
	for i := range items {
		chats[i] = items[i].Chat
	}
	if err := s.attachLabels(ctx, chats); err != nil {
		return err
	}
	for i := range items {
		items[i].Labels = chats[i].Labels
	}
	return nil
}
