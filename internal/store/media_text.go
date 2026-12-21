package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Media text kinds stored in message_media_text.
const (
	MediaTextOCR        = "ocr"
	MediaTextDoc        = "doc"
	MediaTextTranscript = "transcript"
)

// MediaText holds extracted local text for one message's attachments.
type MediaText struct {
	OCR        string
	Doc        string
	Transcript string
}

// Empty reports whether all extracted text fields are blank.
func (m MediaText) Empty() bool {
	return m.OCR == "" && m.Doc == "" && m.Transcript == ""
}

// MediaTextStats summarizes indexed media text for archive_overview / get_status.
type MediaTextStats struct {
	OCRScanned        int
	OCRWithText       int
	OCRPending        int
	DocScanned        int
	DocWithText       int
	DocPending        int
	TranscriptScanned int
	TranscriptText    int
	TranscriptPending int
}

// PendingMediaItem is a message whose local attachment files have not yet been
// scanned for a given media text kind (or whose attachments changed since).
type PendingMediaItem struct {
	ChatID      string
	MessageID   string
	TS          int64
	Attachments []Attachment
	SourceHash  string
}

// DirectChatInfo describes a one-to-one chat for person-boost matching.
type DirectChatInfo struct {
	ChatID string
	Names  []string
}

// ChatTagRules identifies chats and contacts tagged private or no-catchup
// (via contact_tags or chat_labels, with or without a leading "#").
type ChatTagRules struct {
	PrivateChats       map[string]bool
	PrivateContacts    map[string]bool
	NoCatchupChats     map[string]bool
	NoCatchupChatNames map[string]string
}

const mediaTextSchema = `
CREATE TABLE IF NOT EXISTS message_media_text (
	chat_id     TEXT NOT NULL,
	message_id  TEXT NOT NULL,
	kind        TEXT NOT NULL CHECK (kind IN ('ocr', 'doc', 'transcript')),
	text        TEXT NOT NULL DEFAULT '',
	text_folded TEXT NOT NULL DEFAULT '',
	source_hash TEXT NOT NULL DEFAULT '',
	updated_ms  INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chat_id, message_id, kind)
);
CREATE INDEX IF NOT EXISTS message_media_text_kind ON message_media_text(kind, updated_ms);
`

const mediaTextFTSSchema = `
CREATE VIRTUAL TABLE IF NOT EXISTS media_text_fts USING fts5(
	text_folded, content='message_media_text', content_rowid='rowid', tokenize='trigram case_sensitive 1'
);
CREATE TRIGGER IF NOT EXISTS media_text_ai AFTER INSERT ON message_media_text BEGIN
	INSERT INTO media_text_fts(rowid, text_folded) VALUES (new.rowid, new.text_folded);
END;
CREATE TRIGGER IF NOT EXISTS media_text_ad AFTER DELETE ON message_media_text BEGIN
	INSERT INTO media_text_fts(media_text_fts, rowid, text_folded) VALUES ('delete', old.rowid, old.text_folded);
END;
CREATE TRIGGER IF NOT EXISTS media_text_au AFTER UPDATE OF text_folded ON message_media_text
WHEN old.text_folded IS NOT new.text_folded BEGIN
	INSERT INTO media_text_fts(media_text_fts, rowid, text_folded) VALUES ('delete', old.rowid, old.text_folded);
	INSERT INTO media_text_fts(rowid, text_folded) VALUES (new.rowid, new.text_folded);
END;
`

// initMediaTextSchema adds the additive message_media_text table (and its
// FTS5 trigram index when FTS5 is available). Older binaries ignore this table
// because PRAGMA user_version stays unchanged.
func initMediaTextSchema(db *sql.DB, fts bool) error {
	if _, err := db.Exec(mediaTextSchema); err != nil {
		return fmt.Errorf("init media text schema: %w", err)
	}
	if !fts {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	exists, err := hasTable(tx, "media_text_fts")
	if err != nil {
		return err
	}
	if _, err = tx.Exec(mediaTextFTSSchema); err != nil {
		return fmt.Errorf("init media_text_fts: %w", err)
	}
	rebuild := !exists
	if exists {
		var rows, indexed int
		if err = tx.QueryRow(`SELECT count(*) FROM message_media_text`).Scan(&rows); err != nil {
			return err
		}
		if err = tx.QueryRow(`SELECT count(*) FROM media_text_fts_docsize`).Scan(&indexed); err != nil {
			return err
		}
		rebuild = rows != indexed
	}
	if rebuild {
		if _, err = tx.Exec(`INSERT INTO media_text_fts(media_text_fts) VALUES('rebuild')`); err != nil {
			return fmt.Errorf("rebuild media_text_fts: %w", err)
		}
	}
	return tx.Commit()
}

// EmbeddableText combines a message's own text with any non-empty extracted
// OCR, document, or transcript text. When all extracted fields are empty it
// returns msgText verbatim, keeping existing message_embeddings hashes intact.
func EmbeddableText(msgText string, mt MediaText) string {
	if mt.Empty() {
		return msgText
	}
	var parts []string
	if strings.TrimSpace(msgText) != "" {
		parts = append(parts, msgText)
	}
	if strings.TrimSpace(mt.Transcript) != "" {
		parts = append(parts, mt.Transcript)
	}
	if strings.TrimSpace(mt.OCR) != "" {
		parts = append(parts, mt.OCR)
	}
	if strings.TrimSpace(mt.Doc) != "" {
		parts = append(parts, mt.Doc)
	}
	if len(parts) == 0 {
		return msgText
	}
	return strings.Join(parts, "\n")
}

// AttachmentSourceHash fingerprints a message's attachment set so re-scans
// trigger only when files are added or replaced.
func AttachmentSourceHash(atts []Attachment) string {
	h := sha256.New()
	for _, a := range atts {
		fmt.Fprintf(h, "%d|%s|%d|%s\n", a.Ordinal, a.Path, a.Size, a.Mime)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// liveAttachmentHash reads metadata in album order without probing files.
func liveAttachmentHash(ctx context.Context, tx *sql.Tx, chatID, messageID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT ordinal, path, size, mime FROM attachments WHERE chat_id = ? AND message_id = ? ORDER BY ordinal`, chatID, messageID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var files []Attachment
	for rows.Next() {
		var a Attachment
		if err := rows.Scan(&a.Ordinal, &a.Path, &a.Size, &a.Mime); err != nil {
			return "", err
		}
		files = append(files, a)
	}
	return AttachmentSourceHash(files), rows.Err()
}

// SetMediaText stores extracted text (or "" when none was found) for one
// message and kind ('ocr', 'doc', 'transcript'). When the stored text actually
// changes, any stale vector in message_embeddings is deleted so semantic search
// re-embeds the updated content. Storing "" when no text existed before leaves
// existing embeddings untouched. Pass AttachmentSourceHash(files) when
// indexing downloads. Empty hashes are reserved for text without local files.
func (s *Store) SetMediaText(ctx context.Context, chatID, messageID, kind, text, sourceHash string) (bool, error) {
	if chatID == "" || messageID == "" {
		return false, errors.New("store: chat_id and message_id required")
	}
	switch kind {
	case MediaTextOCR, MediaTextDoc, MediaTextTranscript:
	default:
		return false, fmt.Errorf("store: invalid media text kind %q", kind)
	}
	text = strings.TrimSpace(text)
	folded := Fold(text)
	now := time.Now().UnixMilli()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// Do not attach extracted text to an unsent or missing message.
	var msgKind string
	err = tx.QueryRowContext(ctx, `SELECT kind FROM messages WHERE chat_id = ? AND id = ?`, chatID, messageID).Scan(&msgKind)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if msgKind == "unsent" {
		return false, nil
	}

	// Extraction runs outside the transaction and may finish after a new
	// attachment replaced the file or completed an album.
	if sourceHash != "" {
		live, err := liveAttachmentHash(ctx, tx, chatID, messageID)
		if err != nil {
			return false, err
		}
		if live != sourceHash {
			return false, nil
		}
	}
	var prevText string
	err = tx.QueryRowContext(ctx, `
		SELECT text FROM message_media_text WHERE chat_id = ? AND message_id = ? AND kind = ?`,
		chatID, messageID, kind).Scan(&prevText)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	if _, err = tx.ExecContext(ctx, `
		INSERT INTO message_media_text (chat_id, message_id, kind, text, text_folded, source_hash, updated_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, message_id, kind) DO UPDATE SET
			text = excluded.text,
			text_folded = excluded.text_folded,
			source_hash = excluded.source_hash,
			updated_ms = excluded.updated_ms`,
		chatID, messageID, kind, text, folded, sourceHash, now); err != nil {
		return false, err
	}

	changed := prevText != text
	if changed {
		if _, err = tx.ExecContext(ctx, `DELETE FROM message_embeddings WHERE chat_id = ? AND message_id = ?`, chatID, messageID); err != nil {
			return false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if changed {
		s.dropVectorCache()
	}
	return changed, nil
}

// MediaTextForMessage returns extracted OCR/doc/transcript text for one message.
func (s *Store) MediaTextForMessage(ctx context.Context, chatID, messageID string) (MediaText, error) {
	m, err := s.MediaTextForMessages(ctx, []MessageKey{{ChatID: chatID, MessageID: messageID}})
	if err != nil {
		return MediaText{}, err
	}
	return m[MessageKey{ChatID: chatID, MessageID: messageID}], nil
}

// MediaTextForMessages loads extracted OCR/doc/transcript text for a set of
// messages in batched queries (one per 400 ids per chat).
func (s *Store) MediaTextForMessages(ctx context.Context, keys []MessageKey) (map[MessageKey]MediaText, error) {
	out := map[MessageKey]MediaText{}
	byChat := map[string][]string{}
	seen := map[MessageKey]bool{}
	for _, k := range keys {
		if k.ChatID == "" || k.MessageID == "" || seen[k] {
			continue
		}
		seen[k] = true
		byChat[k.ChatID] = append(byChat[k.ChatID], k.MessageID)
	}
	for chatID, ids := range byChat {
		for start := 0; start < len(ids); start += 400 {
			end := min(start+400, len(ids))
			part := ids[start:end]
			args := make([]any, 0, len(part)+1)
			args = append(args, chatID)
			for _, id := range part {
				args = append(args, id)
			}
			rows, err := s.db.QueryContext(ctx, `
				SELECT chat_id, message_id, kind, text FROM message_media_text
				WHERE chat_id = ? AND message_id IN (`+placeholders(len(part))+`) AND text != ''
				  AND EXISTS (SELECT 1 FROM messages m WHERE m.chat_id = message_media_text.chat_id AND m.id = message_media_text.message_id AND m.kind != 'unsent')`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var cID, mID, kind, text string
				if err = rows.Scan(&cID, &mID, &kind, &text); err != nil {
					rows.Close()
					return nil, err
				}
				k := MessageKey{ChatID: cID, MessageID: mID}
				mt := out[k]
				switch kind {
				case MediaTextOCR:
					mt.OCR = text
				case MediaTextDoc:
					mt.Doc = text
				case MediaTextTranscript:
					mt.Transcript = text
				}
				out[k] = mt
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

const (
	sqlIsImageAttachment = `(a.kind IN ('image', 'photo', 'sticker') OR a.mime LIKE 'image/%')`
	sqlIsDocAttachment   = `(a.kind IN ('document', 'file') OR a.mime = 'application/pdf' OR a.mime LIKE 'text/%' OR a.mime LIKE 'application/vnd.%' OR a.mime LIKE 'application/msword%' OR a.mime = 'application/json' OR a.mime = 'application/xml' OR (a.mime = 'application/octet-stream' AND a.kind NOT IN ('image', 'photo', 'sticker', 'video', 'audio', 'voice')))`
	sqlIsAudioAttachment = `(a.kind IN ('audio', 'voice') OR a.mime LIKE 'audio/%')`
)

// PendingMediaForOCR returns newest messages with image/sticker attachments
// that do not yet have an OCR row (or whose attachments changed).
func (s *Store) PendingMediaForOCR(ctx context.Context, limit int, beforeTS int64) ([]PendingMediaItem, error) {
	return s.pendingMedia(ctx, MediaTextOCR, sqlIsImageAttachment, limit, beforeTS)
}

// PendingMediaForDocIndex returns newest messages with document attachments
// that do not yet have a document text row.
func (s *Store) PendingMediaForDocIndex(ctx context.Context, limit int, beforeTS int64) ([]PendingMediaItem, error) {
	return s.pendingMedia(ctx, MediaTextDoc, sqlIsDocAttachment, limit, beforeTS)
}

// PendingMediaForTranscribe returns newest messages with audio/voice
// attachments that do not yet have a transcript row.
func (s *Store) PendingMediaForTranscribe(ctx context.Context, limit int, beforeTS int64) ([]PendingMediaItem, error) {
	return s.pendingMedia(ctx, MediaTextTranscript, sqlIsAudioAttachment, limit, beforeTS)
}

func (s *Store) pendingMedia(ctx context.Context, kind, attPredicate string, limit int, beforeTS int64) ([]PendingMediaItem, error) {
	if limit <= 0 {
		limit = 50
	}
	var args []any
	whereTS := ""
	if beforeTS > 0 {
		whereTS = " AND m.ts < ?"
		args = append(args, beforeTS)
	}
	args = append(args, kind, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.chat_id, m.id, m.ts
		FROM messages m
		WHERE m.kind != 'unsent'`+whereTS+`
		  AND EXISTS (
			SELECT 1 FROM attachments a
			WHERE a.chat_id = m.chat_id AND a.message_id = m.id AND a.path != '' AND `+attPredicate+`
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM message_media_text mt
			WHERE mt.chat_id = m.chat_id AND mt.message_id = m.id AND mt.kind = ?
		  )
		ORDER BY m.ts DESC, m.chat_id ASC, m.id ASC
		LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	var items []PendingMediaItem
	var keys []MessageKey
	for rows.Next() {
		var item PendingMediaItem
		if err = rows.Scan(&item.ChatID, &item.MessageID, &item.TS); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, item)
		keys = append(keys, MessageKey{ChatID: item.ChatID, MessageID: item.MessageID})
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(items) == 0 {
		return nil, nil
	}
	attsByMsg, err := s.AttachmentsForMessages(ctx, keys)
	if err != nil {
		return nil, err
	}
	for i := range items {
		k := MessageKey{ChatID: items[i].ChatID, MessageID: items[i].MessageID}
		items[i].Attachments = attsByMsg[k]
		items[i].SourceHash = AttachmentSourceHash(items[i].Attachments)
	}
	return items, nil
}

// MediaTextCounts reports scanned, with-text, and pending counts for OCR,
// document indexing, and voice transcription.
func (s *Store) MediaTextCounts(ctx context.Context) (MediaTextStats, error) {
	var st MediaTextStats
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM message_media_text WHERE kind = 'ocr'),
		(SELECT COUNT(*) FROM message_media_text WHERE kind = 'ocr' AND text != ''),
		(SELECT COUNT(*) FROM messages m WHERE m.kind != 'unsent'
			AND EXISTS (SELECT 1 FROM attachments a WHERE a.chat_id = m.chat_id AND a.message_id = m.id AND a.path != '' AND `+sqlIsImageAttachment+`)
			AND NOT EXISTS (SELECT 1 FROM message_media_text mt WHERE mt.chat_id = m.chat_id AND mt.message_id = m.id AND mt.kind = 'ocr')),
		(SELECT COUNT(*) FROM message_media_text WHERE kind = 'doc'),
		(SELECT COUNT(*) FROM message_media_text WHERE kind = 'doc' AND text != ''),
		(SELECT COUNT(*) FROM messages m WHERE m.kind != 'unsent'
			AND EXISTS (SELECT 1 FROM attachments a WHERE a.chat_id = m.chat_id AND a.message_id = m.id AND a.path != '' AND `+sqlIsDocAttachment+`)
			AND NOT EXISTS (SELECT 1 FROM message_media_text mt WHERE mt.chat_id = m.chat_id AND mt.message_id = m.id AND mt.kind = 'doc')),
		(SELECT COUNT(*) FROM message_media_text WHERE kind = 'transcript'),
		(SELECT COUNT(*) FROM message_media_text WHERE kind = 'transcript' AND text != ''),
		(SELECT COUNT(*) FROM messages m WHERE m.kind != 'unsent'
			AND EXISTS (SELECT 1 FROM attachments a WHERE a.chat_id = m.chat_id AND a.message_id = m.id AND a.path != '' AND `+sqlIsAudioAttachment+`)
			AND NOT EXISTS (SELECT 1 FROM message_media_text mt WHERE mt.chat_id = m.chat_id AND mt.message_id = m.id AND mt.kind = 'transcript'))`).
		Scan(
			&st.OCRScanned, &st.OCRWithText, &st.OCRPending,
			&st.DocScanned, &st.DocWithText, &st.DocPending,
			&st.TranscriptScanned, &st.TranscriptText, &st.TranscriptPending,
		)
	return st, err
}

// DownloadsForMessages loads download queue records for a batch of messages in
// chunked queries (fixing N+1 lookups in catch_up).
func (s *Store) DownloadsForMessages(ctx context.Context, keys []MessageKey) (map[MessageKey]MediaDownload, error) {
	out := map[MessageKey]MediaDownload{}
	byChat := map[string][]string{}
	seen := map[MessageKey]bool{}
	for _, k := range keys {
		if k.ChatID == "" || k.MessageID == "" || seen[k] {
			continue
		}
		seen[k] = true
		byChat[k.ChatID] = append(byChat[k.ChatID], k.MessageID)
	}
	for chatID, ids := range byChat {
		for start := 0; start < len(ids); start += 400 {
			end := min(start+400, len(ids))
			part := ids[start:end]
			args := make([]any, 0, len(part)+1)
			args = append(args, chatID)
			for _, id := range part {
				args = append(args, id)
			}
			rows, err := s.db.QueryContext(ctx, `
				SELECT `+downloadColumns+` FROM media_downloads
				WHERE chat_id = ? AND message_id IN (`+placeholders(len(part))+`)`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				d, err := scanDownload(rows)
				if err != nil {
					rows.Close()
					return nil, err
				}
				out[MessageKey{ChatID: d.ChatID, MessageID: d.MessageID}] = d
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// MessagesByID looks up messages across all chats matching message_id.
// Used when chat_id is omitted from get_message / get_media (matching wazap).
func (s *Store) MessagesByID(ctx context.Context, messageID string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+messageColumns+` FROM messages WHERE id = ? ORDER BY ts DESC, chat_id ASC LIMIT 10`, messageID)
	if err != nil {
		return nil, err
	}
	return scanMessages(rows)
}

// MessagesAround returns the anchor message plus up to beforeN older messages
// and afterN newer messages from the same chat, chronological, bounded by
// optional since/until timestamps.
func (s *Store) MessagesAround(ctx context.Context, chatID, messageID string, ts int64, beforeN, afterN int, since, until int64) ([]Message, error) {
	var out []Message
	if beforeN > 0 {
		where := []string{"chat_id = ?", "(ts < ? OR (ts = ? AND id < ?))", "kind != 'unsent'"}
		args := []any{chatID, ts, ts, messageID}
		if since > 0 {
			where = append(where, "ts >= ?")
			args = append(args, since)
		}
		if until > 0 {
			where = append(where, "ts < ?")
			args = append(args, until)
		}
		args = append(args, beforeN)
		rows, err := s.db.QueryContext(ctx, `
			SELECT `+messageColumns+` FROM messages
			WHERE `+strings.Join(where, " AND ")+`
			ORDER BY ts DESC, id DESC LIMIT ?`, args...)
		if err != nil {
			return nil, err
		}
		older, err := scanMessages(rows)
		if err != nil {
			return nil, err
		}
		for i := len(older) - 1; i >= 0; i-- {
			out = append(out, older[i])
		}
	}
	anchor, err := s.Message(ctx, chatID, messageID)
	if err == nil && anchor != nil {
		out = append(out, *anchor)
	}
	if afterN > 0 {
		where := []string{"chat_id = ?", "(ts > ? OR (ts = ? AND id > ?))", "kind != 'unsent'"}
		args := []any{chatID, ts, ts, messageID}
		if since > 0 {
			where = append(where, "ts >= ?")
			args = append(args, since)
		}
		if until > 0 {
			where = append(where, "ts < ?")
			args = append(args, until)
		}
		args = append(args, afterN)
		rows, err := s.db.QueryContext(ctx, `
			SELECT `+messageColumns+` FROM messages
			WHERE `+strings.Join(where, " AND ")+`
			ORDER BY ts ASC, id ASC LIMIT ?`, args...)
		if err != nil {
			return nil, err
		}
		newer, err := scanMessages(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, newer...)
	}
	return out, nil
}

// MessagesLater returns up to limit newest non-unsent messages in chatID after
// (anchorTS, anchorID), newest first, bounded by optional since/until.
func (s *Store) MessagesLater(ctx context.Context, chatID string, anchorTS int64, anchorID string, limit int, since, until int64) ([]Message, error) {
	if limit <= 0 {
		limit = 200
	}
	where := []string{"chat_id = ?", "(ts > ? OR (ts = ? AND id > ?))", "kind != 'unsent'"}
	args := []any{chatID, anchorTS, anchorTS, anchorID}
	if since > 0 {
		where = append(where, "ts >= ?")
		args = append(args, since)
	}
	if until > 0 {
		where = append(where, "ts < ?")
		args = append(args, until)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+messageColumns+` FROM messages
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY ts DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	return scanMessages(rows)
}

// TagChatRules loads private and no-catchup chat and contact sets from both
// contact_tags and chat_labels (accepting both "no-catchup" and "private").
func (s *Store) TagChatRules(ctx context.Context) (ChatTagRules, error) {
	rules := ChatTagRules{
		PrivateChats:       map[string]bool{},
		PrivateContacts:    map[string]bool{},
		NoCatchupChats:     map[string]bool{},
		NoCatchupChatNames: map[string]string{},
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.chat_id, l.label, COALESCE(NULLIF(c.name, ''), ct.name, '')
		FROM chat_labels l
		LEFT JOIN chats c ON c.id = l.chat_id
		LEFT JOIN contacts ct ON ct.id = l.chat_id
		WHERE l.label IN ('private', 'no-catchup', 'no_catchup')`)
	if err != nil {
		return rules, err
	}
	for rows.Next() {
		var chatID, label, name string
		if err = rows.Scan(&chatID, &label, &name); err != nil {
			rows.Close()
			return rules, err
		}
		if label == "private" {
			rules.PrivateChats[chatID] = true
		} else {
			rules.NoCatchupChats[chatID] = true
			if name != "" {
				rules.NoCatchupChatNames[chatID] = name
			}
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return rules, err
	}
	rows.Close()

	crows, err := s.db.QueryContext(ctx, `
		SELECT t.contact_id, t.tag, COALESCE(ct.name, '')
		FROM contact_tags t
		LEFT JOIN contacts ct ON ct.id = t.contact_id
		WHERE t.tag IN ('private', 'no-catchup', 'no_catchup')`)
	if err != nil {
		return rules, err
	}
	var privContacts, ncContacts []string
	contactName := map[string]string{}
	for crows.Next() {
		var cID, tag, name string
		if err = crows.Scan(&cID, &tag, &name); err != nil {
			crows.Close()
			return rules, err
		}
		contactName[cID] = name
		if tag == "private" {
			rules.PrivateContacts[cID] = true
			for _, alias := range s.contactIDsFor(cID) {
				rules.PrivateContacts[alias] = true
			}
			privContacts = append(privContacts, cID)
		} else {
			ncContacts = append(ncContacts, cID)
		}
	}
	if err = crows.Err(); err != nil {
		crows.Close()
		return rules, err
	}
	crows.Close()

	// Resolve direct chats belonging to tagged contacts.
	resolveDirect := func(contactIDs []string, dst map[string]bool, names map[string]string) error {
		if len(contactIDs) == 0 {
			return nil
		}
		expanded := make([]string, 0, len(contactIDs))
		for _, id := range contactIDs {
			expanded = append(expanded, s.contactIDsFor(id)...)
		}
		expanded = uniqueNonEmpty(expanded)
		if len(expanded) == 0 {
			return nil
		}
		args := make([]any, len(expanded))
		for i, id := range expanded {
			args[i] = id
		}
		// Older direct imports can lack a roster. A stable link or an
		// incoming peer still protects the whole chat, including our replies.
		values := "(?)" + strings.Repeat(",(?)", len(expanded)-1)
		qrows, err := s.db.QueryContext(ctx, `
			WITH tagged(id) AS (VALUES `+values+`)
			SELECT c.id, COALESCE(NULLIF(c.name, ''), ct.name, '')
			FROM chats c
			LEFT JOIN contacts ct ON ct.id = c.id
			WHERE c.kind = 'individual' AND (
				c.id IN tagged
				OR (c.fb_thread_key > 0 AND ('fbp:' || c.fb_thread_key) IN tagged)
				OR c.id IN (SELECT 'fb:live:' || substr(id,5) FROM tagged WHERE substr(id,1,4)='fbp:')
				OR c.id IN (SELECT chat_id FROM chat_participants WHERE contact_id IN tagged)
				OR c.id IN (SELECT chat_id FROM messages WHERE from_me=0 AND kind!='system' AND sender_id IN tagged)
			)`, args...)
		if err != nil {
			return err
		}
		defer qrows.Close()
		for qrows.Next() {
			var cid, cname string
			if err = qrows.Scan(&cid, &cname); err != nil {
				return err
			}
			dst[cid] = true
			if names != nil && cname != "" {
				names[cid] = cname
			}
		}
		return qrows.Err()
	}
	if err = resolveDirect(privContacts, rules.PrivateChats, nil); err != nil {
		return rules, err
	}
	if err = resolveDirect(ncContacts, rules.NoCatchupChats, rules.NoCatchupChatNames); err != nil {
		return rules, err
	}
	return rules, nil
}

// DirectChatsWithNames returns every one-to-one chat with its chat name and
// linked contact name(s), for broad query person-boost matching.
func (s *Store) DirectChatsWithNames(ctx context.Context) ([]DirectChatInfo, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.name, COALESCE(ct.name, '')
		FROM chats c
		LEFT JOIN contacts ct ON ct.id = c.id
		WHERE c.kind = 'individual'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DirectChatInfo
	for rows.Next() {
		var id, cname, ctname string
		if err = rows.Scan(&id, &cname, &ctname); err != nil {
			return nil, err
		}
		var names []string
		if IsRealName(cname) {
			names = append(names, cname)
		}
		if IsRealName(ctname) && ctname != cname {
			names = append(names, ctname)
		}
		if len(names) > 0 {
			out = append(out, DirectChatInfo{ChatID: id, Names: names})
		}
	}
	return out, rows.Err()
}
