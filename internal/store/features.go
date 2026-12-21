package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

// Reaction is one emoji from one person on one message. A person has at most
// one reaction per message; changing it replaces the emoji.
type Reaction struct {
	ChatID    string
	MessageID string
	SenderID  string
	Emoji     string
	TS        int64
}

// Attachment is one downloaded file on a message. Ordinal is the file's place
// in that message, starting at 0. A photo album has one row per image.
type Attachment struct {
	ChatID    string
	MessageID string
	Ordinal   int
	Path      string
	Mime      string
	Filename  string
	Size      int64
	Kind      string
	// Width and Height are pixels for an image, 0 when unknown.
	Width  int
	Height int
}

// UpsertReaction records or replaces one person's reaction to a message.
func (s *Store) UpsertReaction(ctx context.Context, r Reaction) error {
	if r.Emoji == "" {
		return nil
	}
	r.SenderID = s.CanonicalContactID(r.SenderID)
	_, err := s.db.ExecContext(ctx, upsertReactionSQL,
		r.ChatID, r.MessageID, r.SenderID, r.Emoji, r.TS)
	return err
}

const upsertReactionSQL = `
	INSERT INTO reactions (chat_id, message_id, sender_id, emoji, ts)
	VALUES (?, ?, ?, ?, ?)
	ON CONFLICT(chat_id, message_id, sender_id) DO UPDATE SET
		emoji = excluded.emoji,
		ts    = excluded.ts
	WHERE excluded.ts >= ts AND (excluded.ts != ts OR excluded.emoji != emoji)`

// UpsertReactions records an archive batch in one transaction.
func (s *Store) UpsertReactions(ctx context.Context, reactions []Reaction) error {
	if len(reactions) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, upsertReactionSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range reactions {
		if r.Emoji == "" {
			continue
		}
		if _, err := stmt.ExecContext(ctx, r.ChatID, r.MessageID, s.CanonicalContactID(r.SenderID), r.Emoji, r.TS); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteReaction removes one person's reaction when the retraction is at least
// as new as the stored emoji. An older retraction leaves the newer emoji in
// place. An absent reaction is not an error.
func (s *Store) DeleteReaction(ctx context.Context, chatID, messageID, senderID string, ts int64) error {
	senderID = s.CanonicalContactID(senderID)
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM reactions
		WHERE chat_id = ? AND message_id = ? AND sender_id = ? AND ts <= ?`,
		chatID, messageID, senderID, ts)
	return err
}

// ReactionsForMessages returns the reactions for a set of messages in one chat,
// keyed by message id. The order is by timestamp, then sender.
func (s *Store) ReactionsForMessages(ctx context.Context, chatID string, messageIDs []string) (map[string][]Reaction, error) {
	out := make(map[string][]Reaction, len(messageIDs))
	if len(messageIDs) == 0 {
		return out, nil
	}
	seen := make(map[string]bool, len(messageIDs))
	args := make([]any, 0, len(messageIDs)+1)
	args = append(args, chatID)
	placeholders := make([]string, 0, len(messageIDs))
	for _, id := range messageIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	if len(placeholders) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat_id, message_id, sender_id, emoji, ts FROM reactions
		WHERE chat_id = ? AND message_id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY ts, sender_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r Reaction
		if err = rows.Scan(&r.ChatID, &r.MessageID, &r.SenderID, &r.Emoji, &r.TS); err != nil {
			return nil, err
		}
		out[r.MessageID] = append(out[r.MessageID], r)
	}
	return out, rows.Err()
}

// EditMessage replaces the text of a message that was edited by its sender.
// An edit older than the stored revision is ignored, so a late event cannot
// put an older sentence back. The text change and the embedding delete commit
// together.
func (s *Store) EditMessage(ctx context.Context, chatID, messageID, text string, ts int64) error {
	return s.reviseMessage(ctx, chatID, messageID, `
		UPDATE messages SET
			text = ?,
			text_folded = ?,
			intent = ?,
			kind = CASE WHEN kind = 'unsent' THEN 'text' ELSE kind END,
			edited_ts = ?
		WHERE chat_id = ? AND id = ? AND edited_ts <= ?`,
		text, Fold(text), s.messageIntent(text), ts, chatID, messageID, ts)
}

// UnsendMessage marks a message as removed by its sender and clears its text
// and any locally extracted media text (OCR, doc, transcript).
// A revoke older than the stored revision does not wipe a newer edit.
func (s *Store) UnsendMessage(ctx context.Context, chatID, messageID string, ts int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `
		UPDATE messages SET text = '', text_folded = '', kind = 'unsent', intent = ?, edited_ts = ?
		WHERE chat_id = ? AND id = ? AND edited_ts <= ?`,
		intent.Other, ts, chatID, messageID, ts)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		if err = messageExists(ctx, tx, chatID, messageID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err = clearUnsentIndexes(ctx, tx, chatID, messageID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.dropVectorCache()
	s.dropVisualCache()
	return nil
}

func (s *Store) reviseMessage(ctx context.Context, chatID, messageID, query string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		if err = messageExists(ctx, tx, chatID, messageID); err != nil {
			return err
		}
		return tx.Commit()
	}
	return tx.Commit()
}

func messageExists(ctx context.Context, tx *sql.Tx, chatID, messageID string) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE chat_id = ? AND id = ?`, chatID, messageID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("message %q in chat %q: %w", messageID, chatID, ErrNotFound)
	}
	return err
}

// Only purge a real unsend. An unversioned snapshot cannot supersede a newer edit.
func clearUnsentIndexes(ctx context.Context, tx *sql.Tx, chatID, messageID string) error {
	var unsent bool
	if err := tx.QueryRowContext(ctx, `SELECT kind = 'unsent' FROM messages WHERE chat_id = ? AND id = ?`, chatID, messageID).Scan(&unsent); err != nil {
		return err
	}
	if !unsent {
		return nil
	}
	for _, stmt := range []string{
		`DELETE FROM message_media_text WHERE chat_id = ? AND message_id = ?`,
		`DELETE FROM media_visual_index WHERE chat_id = ? AND message_id = ?`,
		`DELETE FROM message_embeddings WHERE chat_id = ? AND message_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, chatID, messageID); err != nil {
			return err
		}
	}
	return nil
}

// UpsertAttachment records where a downloaded media file lives. A second save
// of the same message and ordinal replaces the file. A different ordinal is
// another file on that message.
func (s *Store) UpsertAttachment(ctx context.Context, a Attachment) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var unchanged bool
	if err = tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM attachments WHERE chat_id = ? AND message_id = ?
			AND ordinal = ? AND path = ? AND size = ? AND mime = ?
		)`,
		a.ChatID, a.MessageID, a.Ordinal, a.Path, a.Size, a.Mime).Scan(&unchanged); err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO attachments (chat_id, message_id, ordinal, path, mime, filename, size, kind, width, height)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, message_id, ordinal) DO UPDATE SET
			path     = excluded.path,
			mime     = excluded.mime,
			filename = excluded.filename,
			size     = excluded.size,
			kind     = excluded.kind,
			width    = excluded.width,
			height   = excluded.height`,
		a.ChatID, a.MessageID, a.Ordinal, a.Path, a.Mime, a.Filename, a.Size, a.Kind, max(a.Width, 0), max(a.Height, 0))
	if err != nil {
		return err
	}
	// Keep the attachment and derived indexes in one transaction. OCR,
	// documents and transcripts use the whole album; visual vectors are per file.
	var removed int64
	if !unchanged {
		res, err := tx.ExecContext(ctx, `DELETE FROM message_media_text WHERE chat_id = ? AND message_id = ?`, a.ChatID, a.MessageID)
		if err != nil {
			return err
		}
		if removed, err = res.RowsAffected(); err != nil {
			return err
		}
		if removed > 0 {
			if _, err = tx.ExecContext(ctx, `DELETE FROM message_embeddings WHERE chat_id = ? AND message_id = ?`, a.ChatID, a.MessageID); err != nil {
				return err
			}
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM media_visual_index WHERE chat_id = ? AND message_id = ? AND ordinal = ? AND (dims = 0 OR source_hash != ?)`,
		a.ChatID, a.MessageID, a.Ordinal, SingleAttachmentSourceHash(a))
	if err != nil {
		return err
	}
	visual, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if removed > 0 {
		s.dropVectorCache()
	}
	if visual > 0 {
		s.dropVisualCache()
	}
	return nil
}

// Attachment returns the first downloaded file for a message.
func (s *Store) Attachment(ctx context.Context, chatID, messageID string) (*Attachment, error) {
	files, err := s.Attachments(ctx, chatID, messageID)
	if err != nil {
		return nil, err
	}
	return &files[0], nil
}

// Attachments returns every downloaded file for a message, in album order.
func (s *Store) Attachments(ctx context.Context, chatID, messageID string) ([]Attachment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+attachmentColumns+` FROM attachments
		WHERE chat_id = ? AND message_id = ?
		ORDER BY ordinal`, chatID, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		if a.Width == 0 && a.Height == 0 {
			a.Width, a.Height = fileImageDimensions(a.Path, a.Mime)
		}
		out = append(out, a)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("attachment for message %q in chat %q: %w", messageID, chatID, ErrNotFound)
	}
	return out, nil
}

// InboundRef is the part of an incoming message needed for a read receipt.
type InboundRef struct {
	ID       string
	SenderID string
	TS       int64
}

// InboundMessages returns incoming messages up to a timestamp, newest first.
func (s *Store) InboundMessages(ctx context.Context, chatID string, until int64, limit int) ([]InboundRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, sender_id, ts FROM messages
		WHERE chat_id = ? AND from_me = 0 AND ts <= ? AND kind NOT IN ('system', 'unsent')
		ORDER BY ts DESC, id DESC LIMIT ?`, chatID, until, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboundRef
	for rows.Next() {
		var m InboundRef
		if err = rows.Scan(&m.ID, &m.SenderID, &m.TS); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
