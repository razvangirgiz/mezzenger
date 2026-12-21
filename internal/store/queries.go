package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// UnreadChat is a chat with at least one message received after its last read
// point, together with the newest message in it.
type UnreadChat struct {
	Chat
	Latest *Message
}

// UnreadChats returns chats with unread received messages, newest first. A chat
// where only the user wrote after the last read point is not included.
func (s *Store) UnreadChats(ctx context.Context, limit int) ([]UnreadChat, error) {
	rows, err := s.db.QueryContext(ctx, `
		WITH counted AS (
			-- One range on messages_chat_unread (chat_id, from_me, ts) per
			-- chat instead of a scan of every message: read history is skipped.
			SELECT c.id AS chat_id,
				(SELECT COUNT(*) FROM messages m
				 WHERE m.chat_id = c.id AND m.from_me = 0 AND m.ts > c.last_read AND m.kind != 'system') AS n
			FROM chats c
		), unread AS (
			SELECT chat_id, n FROM counted WHERE n > 0
		)
		SELECT c.id, c.fb_thread_key, c.kind, c.encrypted,
			COALESCE(NULLIF(c.name, ''), ct.name, ''),
			MAX(c.last_activity, COALESCE(m.ts, 0)), c.last_read, c.snippet,
			u.n, m.id, m.sender_id, m.from_me, m.ts, m.text, m.kind, m.intent
		FROM unread u
		JOIN chats c ON c.id = u.chat_id
		LEFT JOIN contacts ct ON ct.id = c.id
		LEFT JOIN messages m ON m.rowid = (
			SELECT rowid FROM messages WHERE chat_id = c.id ORDER BY ts DESC, id DESC LIMIT 1)
		ORDER BY MAX(c.last_activity, COALESCE(m.ts, 0)) DESC, c.id ASC
		LIMIT ?`, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnreadChat
	for rows.Next() {
		var (
			c        UnreadChat
			latestID sql.NullString
			sender   sql.NullString
			fromMe   sql.NullBool
			ts       sql.NullInt64
			text     sql.NullString
			kind     sql.NullString
			label    sql.NullString
		)
		if err = rows.Scan(&c.ID, &c.FBThreadKey, &c.Kind, &c.Encrypted, &c.Name,
			&c.LastActivity, &c.LastRead, &c.Snippet, &c.UnreadMessages,
			&latestID, &sender, &fromMe, &ts, &text, &kind, &label); err != nil {
			return nil, err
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
		out = append(out, c)
	}
	return out, rows.Err()
}

// UnreadCount returns how many messages the user received after the chat's last
// read point.
func (s *Store) UnreadCount(ctx context.Context, chatID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM messages m JOIN chats c ON c.id = m.chat_id
		WHERE m.chat_id = ? AND m.from_me = 0 AND m.ts > c.last_read AND m.kind != 'system'`, chatID).Scan(&n)
	return n, err
}

// Message returns one message. ErrNotFound is wrapped when the chat has no
// message with that id.
func (s *Store) Message(ctx context.Context, chatID, id string) (*Message, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx, `
		SELECT `+messageColumns+` FROM messages
		WHERE chat_id = ? AND id = ?`, chatID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("message %q in chat %q: %w", id, chatID, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// ChatIDForMessage finds the one chat containing a Messenger message id.
// Live ids are globally assigned by Messenger, but an upgrade can leave the
// message in an archive chat while later events arrive on its replacement.
func (s *Store) ChatIDForMessage(ctx context.Context, id string) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT chat_id FROM messages WHERE id = ? LIMIT 2`, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var chats []string
	for rows.Next() {
		var chatID string
		if err = rows.Scan(&chatID); err != nil {
			return "", err
		}
		chats = append(chats, chatID)
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	if len(chats) == 0 {
		return "", fmt.Errorf("message %q: %w", id, ErrNotFound)
	}
	if len(chats) != 1 {
		return "", fmt.Errorf("message %q is present in multiple chats", id)
	}
	return chats[0], nil
}

// ChatsByID returns the chats for the given ids, with names resolved the same
// way as in Chat and ListChats. Missing ids are absent from the result.
func (s *Store) ChatsByID(ctx context.Context, ids []string) (map[string]Chat, error) {
	out := make(map[string]Chat, len(ids))
	ids = uniqueNonEmpty(ids)
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, chatSelect+` WHERE c.id IN (`+placeholders(len(ids))+`)`, args...)
	if err != nil {
		return nil, err
	}
	chats, err := scanChats(rows)
	if err != nil {
		return nil, err
	}
	for _, c := range chats {
		out[c.ID] = c
	}
	return out, nil
}

// ContactNames maps contact ids to names. Ids without a contact are absent from
// the result.
func (s *Store) ContactNames(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	ids = uniqueNonEmpty(ids)
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name FROM contacts WHERE id IN (`+placeholders(len(ids))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func uniqueNonEmpty(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// UpsertParticipants replaces the participant list of a chat. Importers call it
// after writing the chat, so a re-import also drops people who left.
func (s *Store) UpsertParticipants(ctx context.Context, chatID string, contacts []Contact) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM chat_participants WHERE chat_id = ?`, chatID); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO chat_participants (chat_id, contact_id) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, c := range contacts {
		if c.ID == "" {
			continue
		}
		if _, err = stmt.ExecContext(ctx, chatID, s.CanonicalContactID(c.ID)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ChatParticipants returns the participants of a chat, ordered by name.
func (s *Store) ChatParticipants(ctx context.Context, chatID string) ([]Contact, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT cp.contact_id, COALESCE(ct.name, '')
		FROM chat_participants cp LEFT JOIN contacts ct ON ct.id = cp.contact_id
		WHERE cp.chat_id = ? ORDER BY ct.name, cp.contact_id`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Contact
	for rows.Next() {
		c := Contact{Kind: "contact"}
		if err = rows.Scan(&c.ID, &c.Name); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// HasEncryptedMessages reports whether a chat holds a message from the
// encrypted socket. Those ids are all digits; Lightspeed ids start with
// "mid." and imported ids carry a name.
func (s *Store) HasEncryptedMessages(ctx context.Context, chatID string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM messages WHERE chat_id = ? AND id != '' AND id NOT GLOB '*[^0-9]*')`, chatID).Scan(&found)
	return found, err
}

// ChatByThreadKey returns the chat linked to a live Facebook thread or user id.
func (s *Store) ChatByThreadKey(ctx context.Context, key int64) (*Chat, error) {
	rows, err := s.db.QueryContext(ctx, chatSelect+` WHERE c.fb_thread_key = ? ORDER BY c.encrypted DESC LIMIT 1`, key)
	if err != nil {
		return nil, err
	}
	chats, err := scanChats(rows)
	if err != nil {
		return nil, err
	}
	if len(chats) == 0 {
		return nil, fmt.Errorf("thread key %d: %w", key, ErrNotFound)
	}
	return &chats[0], nil
}

// ChatByLiveJID returns the chat linked to a live group or thread JID.
func (s *Store) ChatByLiveJID(ctx context.Context, jid string) (*Chat, error) {
	rows, err := s.db.QueryContext(ctx, chatSelect+` WHERE c.live_jid = ? ORDER BY c.encrypted DESC LIMIT 1`, jid)
	if err != nil {
		return nil, err
	}
	chats, err := scanChats(rows)
	if err != nil {
		return nil, err
	}
	if len(chats) == 0 {
		return nil, fmt.Errorf("live jid %q: %w", jid, ErrNotFound)
	}
	return &chats[0], nil
}

// SetLiveJID links a chat to a live group or thread JID.
// A JID that already belongs to another chat is refused. Replacing the live
// endpoint of an imported chat revokes its owner confirmation.
func (s *Store) SetLiveJID(ctx context.Context, chatID, jid string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if jid != "" {
		owner, found, err := otherChat(ctx, tx, `SELECT id FROM chats WHERE live_jid = ? AND id != ?`, jid, chatID)
		if err != nil {
			return err
		}
		if found {
			return &LinkConflictError{Field: "live_jid", Value: jid, OwnerID: owner}
		}
	}
	var oldKey int64
	var oldJID string
	if err = tx.QueryRowContext(ctx, `SELECT fb_thread_key, live_jid FROM chats WHERE id = ?`, chatID).Scan(&oldKey, &oldJID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE chats SET live_jid = ? WHERE id = ?`, jid, chatID)
	if err != nil {
		return err
	}
	if err = updatedChat(ctx, tx, res, chatID); err != nil {
		return err
	}
	if err = revokeChangedLinkConfirmation(ctx, tx, chatID, oldKey, oldJID, oldKey, jid); err != nil {
		return err
	}
	return tx.Commit()
}

// SetThreadKey links a chat to a live Facebook thread or user id.
// A key that already belongs to another chat is refused. Replacing the live
// endpoint of an imported chat revokes its owner confirmation.
func (s *Store) SetThreadKey(ctx context.Context, chatID string, key int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if key != 0 {
		owner, found, err := otherChat(ctx, tx, `SELECT id FROM chats WHERE fb_thread_key = ? AND id != ?`, key, chatID)
		if err != nil {
			return err
		}
		if found {
			return &LinkConflictError{Field: "fb_thread_key", Value: strconv.FormatInt(key, 10), OwnerID: owner}
		}
	}
	var oldKey int64
	var oldJID string
	if err = tx.QueryRowContext(ctx, `SELECT fb_thread_key, live_jid FROM chats WHERE id = ?`, chatID).Scan(&oldKey, &oldJID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE chats SET fb_thread_key = ? WHERE id = ?`, key, chatID)
	if err != nil {
		return err
	}
	if err = updatedChat(ctx, tx, res, chatID); err != nil {
		return err
	}
	if err = revokeChangedLinkConfirmation(ctx, tx, chatID, oldKey, oldJID, key, oldJID); err != nil {
		return err
	}
	return tx.Commit()
}

// updatedChat treats an update that changed nothing as success when the chat
// is already in the requested state. SQLite reports zero changed rows for that
// case and also for a missing chat, so a missing chat is checked separately.
func updatedChat(ctx context.Context, tx *sql.Tx, res sql.Result, chatID string) error {
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed > 0 {
		return nil
	}
	var one int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM chats WHERE id = ?`, chatID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("chat %q: %w", chatID, ErrNotFound)
	}
	return err
}

// TouchChat moves a chat's last activity forward without changing its read
// state, so a new live message counts as unread.
func (s *Store) TouchChat(ctx context.Context, chatID string, ts int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE chats SET last_activity = MAX(last_activity, ?) WHERE id = ?`, ts, chatID)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return fmt.Errorf("chat %q: %w", chatID, ErrNotFound)
	}
	return nil
}

// NoteThreadActivity applies a Messenger thread row: last activity moves
// forward only, the snippet is replaced only by one at least as new as the
// stored activity, and last_read moves forward to the read watermark. A chat
// with no stored messages still sorts by its real activity this way.
func (s *Store) NoteThreadActivity(ctx context.Context, chatID string, ts int64, snippet string, readTS int64) error {
	snippet = strings.TrimSpace(snippet)
	res, err := s.db.ExecContext(ctx, `
		UPDATE chats SET
			snippet       = CASE WHEN ?1 != '' AND ?2 > 0 AND ?2 >= last_activity THEN ?1 ELSE snippet END,
			last_activity = MAX(last_activity, ?2),
			last_read     = MAX(last_read, ?3)
		WHERE id = ?4`, snippet, ts, readTS, chatID)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return fmt.Errorf("chat %q: %w", chatID, ErrNotFound)
	}
	return nil
}
