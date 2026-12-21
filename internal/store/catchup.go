package store

import "context"

type CatchUpChat struct {
	ID, Name, Kind string
	Unread, Recent int
	Preview        []Message
}

type CatchUpInbox struct {
	Chats                       []CatchUpChat
	UnreadChats, UnreadMessages int
	RecentChats, RecentMessages int
}

// CatchUp returns unread incoming messages in conversations whose newest
// non-system message is incoming, ignoring retracted outgoing messages. The cutoff splits unread activity, including
// within a chat. Previews are newest first, up to three recent or one older.
func (s *Store) CatchUp(ctx context.Context, since int64, limit int) (CatchUpInbox, error) {
	rules, err := s.TagChatRules(ctx)
	if err != nil {
		return CatchUpInbox{}, err
	}
	for id := range rules.NoCatchupChats {
		rules.PrivateChats[id] = true
	}
	// The same visibility must apply to the latest message, the totals,
	// and every preview, before the chat limit and media enrichment.
	where, args := excludeSearchRows(nil, nil, rules.PrivateChats, rules.PrivateContacts)
	args = append(args, since, clampLimit(limit), since)
	rows, err := s.db.QueryContext(ctx, `
		WITH visible AS NOT MATERIALIZED (
			SELECT m.rowid AS rid, m.chat_id, m.id, m.ts, m.kind, m.from_me
			FROM messages m`+searchWhere(where)+`
		), counted AS MATERIALIZED (
			SELECT c.id, c.last_read, latest.rowid AS latest_rowid, latest.ts,
				(SELECT COUNT(*) FROM visible m
				 WHERE m.chat_id = c.id AND m.from_me = 0 AND m.kind != 'system' AND m.ts > c.last_read) AS unread,
				(SELECT COUNT(*) FROM visible m
				 WHERE m.chat_id = c.id AND m.from_me = 0 AND m.kind != 'system'
				 AND m.ts >= MAX(c.last_read + 1, ?)) AS recent
			FROM chats c
			JOIN messages latest ON latest.rowid = (
				SELECT rid FROM visible WHERE chat_id = c.id AND ts > c.last_read AND kind != 'system'
					AND NOT (from_me = 1 AND kind = 'unsent')
				ORDER BY ts DESC, id DESC LIMIT 1)
			WHERE latest.from_me = 0
		), page AS MATERIALIZED (
			SELECT *, COUNT(*) OVER () AS unread_chats, SUM(unread) OVER () AS unread_messages,
				SUM(recent > 0) OVER () AS recent_chats, SUM(recent) OVER () AS recent_messages
			FROM counted
			ORDER BY ts DESC, id ASC
			LIMIT ?
		)
		SELECT p.id, COALESCE(NULLIF(c.name, ''), ct.name, ''), c.kind, p.unread, p.recent,
			p.unread_chats, p.unread_messages, p.recent_chats, p.recent_messages,
			`+prefixedColumns("m.", messageColumns)+`
		FROM page p
		JOIN chats c ON c.id = p.id LEFT JOIN contacts ct ON ct.id = p.id
		JOIN messages m ON m.rowid IN (
			SELECT rid FROM visible WHERE chat_id = p.id AND from_me = 0 AND kind != 'system'
				AND ts >= MAX(p.last_read + 1, CASE WHEN p.recent > 0 THEN ? ELSE p.ts END)
				AND (p.recent > 0 OR rid = p.latest_rowid)
			ORDER BY ts DESC, id DESC LIMIT 3)
		ORDER BY p.ts DESC, p.id ASC, m.ts DESC, m.id DESC`, args...)
	if err != nil {
		return CatchUpInbox{}, err
	}
	defer rows.Close()
	var out CatchUpInbox
	for rows.Next() {
		var c CatchUpChat
		var m Message
		if err = rows.Scan(&c.ID, &c.Name, &c.Kind, &c.Unread, &c.Recent,
			&out.UnreadChats, &out.UnreadMessages, &out.RecentChats, &out.RecentMessages,
			&m.ChatID, &m.ID, &m.SenderID, &m.FromMe, &m.TS, &m.Text, &m.Kind, &m.EditedTS, &m.Intent); err != nil {
			return CatchUpInbox{}, err
		}
		if len(out.Chats) == 0 || out.Chats[len(out.Chats)-1].ID != c.ID {
			out.Chats = append(out.Chats, c)
		}
		chat := &out.Chats[len(out.Chats)-1]
		chat.Preview = append(chat.Preview, m)
	}
	return out, rows.Err()
}

// LatestMessageTS is the newest stored message time across the whole archive.
func (s *Store) LatestMessageTS(ctx context.Context) (int64, error) {
	var latest int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(ts), 0) FROM messages`).Scan(&latest)
	return latest, err
}
