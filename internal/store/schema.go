package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

// baseSchema creates a database from scratch. It only ever creates missing
// tables: columns added after the first release are handled by migrate, which
// tracks PRAGMA user_version.
const baseSchema = `
CREATE TABLE IF NOT EXISTS chats (
	id            TEXT PRIMARY KEY,
	fb_thread_key INTEGER NOT NULL DEFAULT 0,
	live_jid      TEXT NOT NULL DEFAULT '',
	link_confirmed INTEGER NOT NULL DEFAULT 0,
	kind          TEXT NOT NULL,
	encrypted     INTEGER NOT NULL DEFAULT 0,
	name          TEXT NOT NULL DEFAULT '',
	last_activity INTEGER NOT NULL DEFAULT 0,
	last_read     INTEGER NOT NULL DEFAULT 0,
	snippet       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS chats_fb_thread_key ON chats(fb_thread_key);
CREATE TABLE IF NOT EXISTS contacts (
	id   TEXT PRIMARY KEY,
	name TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
	chat_id     TEXT NOT NULL,
	id          TEXT NOT NULL,
	sender_id   TEXT NOT NULL,
	from_me     INTEGER NOT NULL,
	ts          INTEGER NOT NULL,
	text        TEXT NOT NULL DEFAULT '',
	text_folded TEXT NOT NULL DEFAULT '',
	kind        TEXT NOT NULL DEFAULT 'text',
	edited_ts   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chat_id, id)
);
CREATE INDEX IF NOT EXISTS messages_chat_latest ON messages(chat_id, ts, id);
CREATE TABLE IF NOT EXISTS reactions (
	chat_id    TEXT NOT NULL,
	message_id TEXT NOT NULL,
	sender_id  TEXT NOT NULL,
	emoji      TEXT NOT NULL,
	ts         INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chat_id, message_id, sender_id)
);
CREATE INDEX IF NOT EXISTS reactions_message ON reactions(chat_id, message_id);
CREATE TABLE IF NOT EXISTS attachments (
	chat_id    TEXT NOT NULL,
	message_id TEXT NOT NULL,
	ordinal    INTEGER NOT NULL DEFAULT 0,
	path       TEXT NOT NULL,
	mime       TEXT NOT NULL DEFAULT '',
	filename   TEXT NOT NULL DEFAULT '',
	size       INTEGER NOT NULL DEFAULT 0,
	kind       TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (chat_id, message_id, ordinal)
);
`

// ftsSchema adds the trigram index and the triggers that keep it in sync with
// the messages table. It is created only when SQLite has FTS5 and the trigram
// tokenizer; otherwise search falls back to scanning text_folded.
const ftsSchema = `
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	text_folded, content='messages', content_rowid='rowid', tokenize='trigram case_sensitive 1'
);
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, text_folded) VALUES (new.rowid, new.text_folded);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, text_folded) VALUES ('delete', old.rowid, old.text_folded);
END;
CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE OF text_folded ON messages
WHEN old.text_folded IS NOT new.text_folded BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, text_folded) VALUES ('delete', old.rowid, old.text_folded);
	INSERT INTO messages_fts(rowid, text_folded) VALUES (new.rowid, new.text_folded);
END;
`

// v2Schema adds the participant links used to resolve a contact to a chat, and
// an index for unread counts. Both are safe to create on every open.
const v2Schema = `
CREATE TABLE IF NOT EXISTS chat_participants (
	chat_id    TEXT NOT NULL,
	contact_id TEXT NOT NULL,
	PRIMARY KEY (chat_id, contact_id)
);
CREATE INDEX IF NOT EXISTS chat_participants_contact ON chat_participants(contact_id);
CREATE INDEX IF NOT EXISTS messages_chat_unread ON messages(chat_id, from_me, ts);
`

const schemaVersion = 19

// migrate brings an existing database to schemaVersion. Migration 1 adds
// messages.text_folded and fills it. Migration 2 adds participant links and the
// unread index. Migration 3 adds the live group JID. Migration 4 adds reactions,
// attachments and the edited marker. Migration 5 adds the arrival index used by
// the incremental feed. Migration 6 adds the embedding table used by semantic
// search. Migration 7 adds messages.intent and fills it. Migration 8 adds chat
// labels. Migration 9 replaces the literal "username" placeholder on live chats
// and contacts with the numeric Facebook id. Migration 10 adds the group member
// roster. Migration 11 adds contact tags, notes and tag suggestions. It creates
// empty tables and does not rewrite existing rows. Migration 12 lets one message
// keep several files by adding attachments.ordinal and widening the primary key.
// Migration 13 adds contact facts. The table starts empty. Contacts, tags,
// notes, messages and attachments are not rewritten. Migration 14 adds the
// indexes the read tools use for the newest message in a chat, an intent
// feed, a sender lookup, and a chat-scoped embedding scan. It replaces the
// narrower messages_chat_ts and messages_intent indexes. Migration 15 keeps
// one chat per live thread key and one chat per live JID. A duplicate key is
// cleared on every chat except the one with the most messages. Messages stay
// on the chat where they were stored. Migration 16 adds contact aliases, fact
// proposals and image dimensions on attachments. It then folds live chats
// that were stored twice (a one-to-one thread saved as a "@g.us" group, and a
// group saved once by roster and once by messages) into the chat that holds
// the conversation, and re-reads messages tagged other with the wider
// vocabulary. Rows are moved, never dropped; see chatmerge.go and identity.go.
// Identity merges wait for an owner-confirmed archive/live link.
// Migration 17 adds media_downloads, the persisted queue of live media still
// to fetch, with a payload version per row. It starts empty.
// Migration 18 invalidates embeddings when text changes and clears any text
// that past imports left on unsent messages. Migration 19 records whether an
// archive/live association was confirmed by the owner and revokes the old
// automatic associations, which were only name matches and could be spoofed.
// A fresh database starts at user_version 0, so it runs these migrations too.
func migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version > schemaVersion {
		return fmt.Errorf("schema version %d is newer than this binary (%d)", version, schemaVersion)
	}
	if version < 1 {
		if err := addFoldedText(db); err != nil {
			return err
		}
	}
	if version < 2 {
		if _, err := db.Exec(v2Schema); err != nil {
			return fmt.Errorf("migration 2: %w", err)
		}
	}
	if version < 3 {
		if err := addLiveJID(db); err != nil {
			return err
		}
	}
	if version < 4 {
		if err := addMessageFeatures(db); err != nil {
			return err
		}
	}
	if version < 5 {
		if err := addArrivalIndex(db); err != nil {
			return err
		}
	}
	if version < 6 {
		if err := addEmbeddings(db); err != nil {
			return err
		}
	}
	if version < 7 {
		if err := addIntent(db); err != nil {
			return err
		}
	}
	if version < 8 {
		if err := addChatLabels(db); err != nil {
			return err
		}
	}
	if version < 9 {
		if err := backfillUsernamePlaceholder(db); err != nil {
			return err
		}
	}
	if version < 10 {
		if err := addGroupMembers(db); err != nil {
			return err
		}
	}
	if version < 11 {
		if err := addContactTags(db); err != nil {
			return err
		}
	}
	if version < 12 {
		if err := addAttachmentOrdinal(db); err != nil {
			return err
		}
	}
	if version < 13 {
		if err := addContactFacts(db); err != nil {
			return err
		}
	}
	if version < 14 {
		if err := addReadIndexes(db); err != nil {
			return err
		}
	}
	if version < 15 {
		if err := addChatLinkUniqueness(db); err != nil {
			return err
		}
	}
	if version < 16 {
		if err := migrateIdentityAndMedia(db); err != nil {
			return fmt.Errorf("migration 16: %w", err)
		}
	}
	// Migration 17 runs at version 17 too: an earlier build of it created
	// media_downloads without the version column and already set
	// user_version to 17. It is idempotent, so it repairs that table.
	if version <= 17 {
		if err := addMediaDownloads(db); err != nil {
			return err
		}
	}
	return nil
}

// Finish after initFTS, so clearing text can safely use the repaired index's triggers.
func finishMessageMigration(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version >= schemaVersion {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if version < 18 {
		if _, err = tx.Exec(`
			CREATE TRIGGER IF NOT EXISTS messages_invalidate_embedding
			AFTER UPDATE OF text ON messages WHEN old.text IS NOT new.text BEGIN
				DELETE FROM message_embeddings WHERE chat_id = old.chat_id AND message_id = old.id;
			END;`); err != nil {
			return err
		}
		if _, err = tx.Exec(`
			UPDATE messages SET text = '', text_folded = '', intent = ?
			WHERE kind = 'unsent' AND (text != '' OR text_folded != '' OR intent != ?)`, intent.Other, intent.Other); err != nil {
			return err
		}
	}
	if version < 19 {
		if err = addLinkConfirmation(tx); err != nil {
			return fmt.Errorf("migration 19: %w", err)
		}
	}
	if _, err = tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// addLinkConfirmation marks whether an archive/live association was confirmed
// by the owner. Associations written before this column existed were automatic
// name matches, so they are revoked: the messages stay in the archive chat and
// the owner can confirm the match explicitly, then merge the live chat back.
func addLinkConfirmation(tx *sql.Tx) error {
	has, err := hasColumn(tx, "chats", "link_confirmed")
	if err != nil {
		return err
	}
	if !has {
		if _, err = tx.Exec(`ALTER TABLE chats ADD COLUMN link_confirmed INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add chats.link_confirmed: %w", err)
		}
	}
	rows, err := tx.Query(`SELECT id FROM chats WHERE link_confirmed = 0 AND (fb_thread_key != 0 OR live_jid != '')`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if !HasLiveChatID(id) {
			ids = append(ids, id)
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, id := range ids {
		if _, err = tx.Exec(`UPDATE chats SET fb_thread_key = 0, live_jid = '' WHERE id = ?`, id); err != nil {
			return fmt.Errorf("revoke unconfirmed archive link %s: %w", id, err)
		}
	}
	return nil
}

func addIntent(db *sql.DB) error {
	has, err := hasColumn(db, "messages", "intent")
	if err != nil {
		return err
	}
	if !has {
		if _, err = db.Exec(`ALTER TABLE messages ADD COLUMN intent TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add messages.intent: %w", err)
		}
	}
	if _, err = db.Exec(`CREATE INDEX IF NOT EXISTS messages_intent ON messages(intent)`); err != nil {
		return fmt.Errorf("migration 7: %w", err)
	}
	return backfillIntent(db)
}

func backfillIntent(db *sql.DB) error {
	classify := intent.Rule()
	const batch = 500
	var last int64
	for {
		rows, err := db.Query(`SELECT rowid, text FROM messages WHERE rowid > ? AND intent = '' ORDER BY rowid LIMIT ?`, last, batch)
		if err != nil {
			return fmt.Errorf("read messages to classify: %w", err)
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
				return err
			}
			item.intent = classify.Classify(text)
			if !intent.Valid(item.intent) {
				item.intent = intent.Other
			}
			todo = append(todo, item)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(todo) == 0 {
			return nil
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		stmt, err := tx.Prepare(`UPDATE messages SET intent = ? WHERE rowid = ? AND intent = ''`)
		if err != nil {
			tx.Rollback()
			return err
		}
		for _, item := range todo {
			if _, err = stmt.Exec(item.intent, item.id); err != nil {
				stmt.Close()
				tx.Rollback()
				return err
			}
		}
		stmt.Close()
		if err = tx.Commit(); err != nil {
			return err
		}
		last = todo[len(todo)-1].id
	}
}

// backfillUsernamePlaceholder rewrites the Messenger placeholder "username"
// to the numeric id already stored on the row. Real names are left alone.
// A later live sync replaces the id once the profile name is known.
func backfillUsernamePlaceholder(db *sql.DB) error {
	if _, err := db.Exec(`
		UPDATE contacts
		SET name = substr(id, 5)
		WHERE id LIKE 'fbp:%'
		  AND substr(id, 5) GLOB '[0-9]*'
		  AND substr(id, 5) NOT GLOB '*[^0-9]*'
		  AND lower(trim(name)) = 'username';

		UPDATE chats
		SET name = CASE
			WHEN fb_thread_key > 0 THEN CAST(fb_thread_key AS TEXT)
			WHEN id LIKE 'fb:live:%' AND id NOT LIKE 'fb:live:group:%'
			     AND substr(id, 9) GLOB '[0-9]*'
			     AND substr(id, 9) NOT GLOB '*[^0-9]*'
				THEN substr(id, 9)
			WHEN kind = 'group' AND live_jid != '' THEN
				'Group ' || CASE
					WHEN instr(live_jid, '@') > 1 THEN substr(live_jid, 1, instr(live_jid, '@') - 1)
					ELSE live_jid
				END
			ELSE name
		END
		WHERE lower(trim(name)) = 'username'
		  AND (
			fb_thread_key > 0
			OR (
				id LIKE 'fb:live:%' AND id NOT LIKE 'fb:live:group:%'
				AND substr(id, 9) GLOB '[0-9]*'
				AND substr(id, 9) NOT GLOB '*[^0-9]*'
			)
			OR (kind = 'group' AND live_jid != '')
		  );

		UPDATE chats
		SET name = 'Group ' || CASE
			WHEN instr(live_jid, '@') > 1 THEN substr(live_jid, 1, instr(live_jid, '@') - 1)
			ELSE live_jid
		END
		WHERE kind = 'group'
		  AND live_jid != ''
		  AND lower(trim(name)) IN ('group: username', 'group:username');
	`); err != nil {
		return fmt.Errorf("migration 9: %w", err)
	}
	return nil
}

func addContactTags(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS contact_tags (
			contact_id TEXT NOT NULL,
			tag        TEXT NOT NULL,
			source     TEXT NOT NULL CHECK (source IN ('manual', 'suggested_accepted')),
			created_at INTEGER NOT NULL,
			PRIMARY KEY (contact_id, tag)
		);
		CREATE INDEX IF NOT EXISTS contact_tags_tag ON contact_tags(tag);
		CREATE TABLE IF NOT EXISTS contact_notes (
			contact_id TEXT PRIMARY KEY,
			note       TEXT NOT NULL CHECK (length(note) > 0),
			updated_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS contact_tag_suggestions (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			contact_id TEXT NOT NULL,
			tag        TEXT NOT NULL,
			reason     TEXT NOT NULL,
			confidence REAL NOT NULL CHECK (confidence >= 0 AND confidence <= 1),
			status     TEXT NOT NULL CHECK (status IN ('pending', 'accepted', 'rejected')),
			UNIQUE (contact_id, tag)
		);
		CREATE INDEX IF NOT EXISTS contact_tag_suggestions_status ON contact_tag_suggestions(status, contact_id);
	`); err != nil {
		return fmt.Errorf("migration 11: %w", err)
	}
	return nil
}

// addChatLinkUniqueness stops two chats from claiming the same live thread
// key or the same live JID. Lookup by those columns returns one row, so a
// duplicate sends later messages into whichever chat the query happens to
// read. The keeper is the chat with the most stored messages. Ties prefer
// the encrypted chat, then the smaller id, so the choice is stable.
func addChatLinkUniqueness(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("migration 15: %w", err)
	}
	defer tx.Rollback()
	if err = dedupeThreadKeys(tx); err != nil {
		return err
	}
	if err = dedupeLiveJIDs(tx); err != nil {
		return err
	}
	if _, err = tx.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS chats_fb_thread_key_unique
			ON chats(fb_thread_key) WHERE fb_thread_key != 0;
		CREATE UNIQUE INDEX IF NOT EXISTS chats_live_jid_unique
			ON chats(live_jid) WHERE live_jid != '';
	`); err != nil {
		return fmt.Errorf("migration 15: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("migration 15: %w", err)
	}
	return nil
}

func dedupeThreadKeys(tx *sql.Tx) error {
	rows, err := tx.Query(`
		SELECT fb_thread_key FROM chats
		WHERE fb_thread_key != 0
		GROUP BY fb_thread_key
		HAVING COUNT(*) > 1`)
	if err != nil {
		return fmt.Errorf("migration 15: %w", err)
	}
	var keys []int64
	for rows.Next() {
		var key int64
		if err = rows.Scan(&key); err != nil {
			rows.Close()
			return fmt.Errorf("migration 15: %w", err)
		}
		keys = append(keys, key)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("migration 15: %w", err)
	}
	rows.Close()
	for _, key := range keys {
		if err = keepOneThreadKey(tx, key); err != nil {
			return err
		}
	}
	return nil
}

func keepOneThreadKey(tx *sql.Tx, key int64) error {
	ids, err := chatIDsByKey(tx, `SELECT id FROM chats WHERE fb_thread_key = ?`, key)
	if err != nil {
		return err
	}
	if len(ids) < 2 {
		return nil
	}
	for _, id := range ids[1:] {
		if _, err = tx.Exec(`UPDATE chats SET fb_thread_key = 0 WHERE id = ? AND fb_thread_key = ?`, id, key); err != nil {
			return fmt.Errorf("migration 15: %w", err)
		}
	}
	return nil
}

func dedupeLiveJIDs(tx *sql.Tx) error {
	rows, err := tx.Query(`
		SELECT live_jid FROM chats
		WHERE live_jid != ''
		GROUP BY live_jid
		HAVING COUNT(*) > 1`)
	if err != nil {
		return fmt.Errorf("migration 15: %w", err)
	}
	var jids []string
	for rows.Next() {
		var jid string
		if err = rows.Scan(&jid); err != nil {
			rows.Close()
			return fmt.Errorf("migration 15: %w", err)
		}
		jids = append(jids, jid)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("migration 15: %w", err)
	}
	rows.Close()
	for _, jid := range jids {
		ids, err := chatIDsByKey(tx, `SELECT id FROM chats WHERE live_jid = ?`, jid)
		if err != nil {
			return err
		}
		if len(ids) < 2 {
			continue
		}
		for _, id := range ids[1:] {
			if _, err = tx.Exec(`UPDATE chats SET live_jid = '' WHERE id = ? AND live_jid = ?`, id, jid); err != nil {
				return fmt.Errorf("migration 15: %w", err)
			}
		}
	}
	return nil
}

// chatIDsByKey returns the chats that share a link, keeper first.
func chatIDsByKey(tx *sql.Tx, query string, arg any) ([]string, error) {
	rows, err := tx.Query(query+`
		ORDER BY (SELECT COUNT(*) FROM messages m WHERE m.chat_id = chats.id) DESC,
			encrypted DESC, id ASC`, arg)
	if err != nil {
		return nil, fmt.Errorf("migration 15: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("migration 15: %w", err)
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("migration 15: %w", err)
	}
	return ids, nil
}

// addContactFacts stores one remembered item per row: what a person asked,
// what was promised, the next step, or a detail. Closing a next step sets
// status to resolved and leaves the row in place. The unique index keeps a
// second open row with the same contact, kind and text from being inserted.
// A resolved row does not block a later open row with the same text.
func addContactFacts(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS contact_facts (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			contact_id        TEXT NOT NULL,
			kind              TEXT NOT NULL CHECK (kind IN ('asked_about', 'promised', 'next_step', 'detail')),
			body              TEXT NOT NULL CHECK (length(trim(body)) > 0),
			status            TEXT NOT NULL CHECK (status IN ('open', 'resolved')) DEFAULT 'open',
			source_chat_id    TEXT NOT NULL DEFAULT '',
			source_message_id TEXT NOT NULL DEFAULT '',
			created_at        INTEGER NOT NULL,
			updated_at        INTEGER NOT NULL,
			resolved_at       INTEGER NOT NULL DEFAULT 0,
			CHECK (
				(status = 'open' AND resolved_at = 0)
				OR (status = 'resolved' AND resolved_at > 0)
			)
		);
		CREATE INDEX IF NOT EXISTS contact_facts_contact ON contact_facts(contact_id, status, created_at);
		CREATE INDEX IF NOT EXISTS contact_facts_open_next ON contact_facts(kind, status, created_at);
		CREATE UNIQUE INDEX IF NOT EXISTS contact_facts_open_body
			ON contact_facts(contact_id, kind, body) WHERE status = 'open';
	`); err != nil {
		return fmt.Errorf("migration 13: %w", err)
	}
	return nil
}

func addGroupMembers(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS group_members (
			chat_id    TEXT NOT NULL,
			contact_id TEXT NOT NULL,
			admin      INTEGER NOT NULL DEFAULT 0,
			updated_ms INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (chat_id, contact_id)
		);
		CREATE INDEX IF NOT EXISTS group_members_contact ON group_members(contact_id);
	`); err != nil {
		return fmt.Errorf("migration 10: %w", err)
	}
	return nil
}

func addChatLabels(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS chat_labels (
			chat_id TEXT NOT NULL,
			label   TEXT NOT NULL,
			PRIMARY KEY (chat_id, label)
		);
		CREATE INDEX IF NOT EXISTS chat_labels_label ON chat_labels(label);
	`); err != nil {
		return fmt.Errorf("migration 8: %w", err)
	}
	return nil
}

func addEmbeddings(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS message_embeddings (
			chat_id    TEXT NOT NULL,
			message_id TEXT NOT NULL,
			model      TEXT NOT NULL,
			dims       INTEGER NOT NULL,
			vector     BLOB NOT NULL,
			text_hash  TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (chat_id, message_id)
		);
		CREATE INDEX IF NOT EXISTS message_embeddings_model ON message_embeddings(model);
	`); err != nil {
		return fmt.Errorf("migration 6: %w", err)
	}
	return nil
}

// addReadIndexes speeds up the archive read tools.
// messages_chat_latest serves "newest message in this chat", including the id
// tie-break. messages_intent_arrival serves an intent feed ordered by arrival.
// messages_sender_chat serves "did this person write in this chat".
// message_embeddings_model_chat serves a semantic search limited to one chat.
func addReadIndexes(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE INDEX IF NOT EXISTS messages_chat_latest ON messages(chat_id, ts, id);
		DROP INDEX IF EXISTS messages_chat_ts;
		CREATE INDEX IF NOT EXISTS messages_intent_arrival ON messages(intent, ts, chat_id, id);
		DROP INDEX IF EXISTS messages_intent;
		CREATE INDEX IF NOT EXISTS messages_sender_chat ON messages(sender_id, chat_id, from_me);
		CREATE INDEX IF NOT EXISTS message_embeddings_model_chat ON message_embeddings(model, chat_id);
	`); err != nil {
		return fmt.Errorf("migration 14: %w", err)
	}
	return nil
}

func addArrivalIndex(db *sql.DB) error {
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS messages_arrival ON messages(ts, chat_id, id)`); err != nil {
		return fmt.Errorf("migration 5: %w", err)
	}
	return nil
}

func addMessageFeatures(db *sql.DB) error {
	has, err := hasColumn(db, "messages", "edited_ts")
	if err != nil {
		return err
	}
	if !has {
		if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN edited_ts INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add messages.edited_ts: %w", err)
		}
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS reactions (
			chat_id    TEXT NOT NULL,
			message_id TEXT NOT NULL,
			sender_id  TEXT NOT NULL,
			emoji      TEXT NOT NULL,
			ts         INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (chat_id, message_id, sender_id)
		);
		CREATE INDEX IF NOT EXISTS reactions_message ON reactions(chat_id, message_id);
		CREATE TABLE IF NOT EXISTS attachments (
			chat_id    TEXT NOT NULL,
			message_id TEXT NOT NULL,
			path       TEXT NOT NULL,
			mime       TEXT NOT NULL DEFAULT '',
			filename   TEXT NOT NULL DEFAULT '',
			size       INTEGER NOT NULL DEFAULT 0,
			kind       TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (chat_id, message_id)
		);`); err != nil {
		return fmt.Errorf("migration 4: %w", err)
	}
	return nil
}

// addAttachmentOrdinal lets one message store several files. A photo album is
// one message with one row per image. Existing rows stay at ordinal 0.
func addAttachmentOrdinal(db *sql.DB) error {
	has, err := hasColumn(db, "attachments", "ordinal")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("migration 12: %w", err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`
		CREATE TABLE attachments_v12 (
			chat_id    TEXT NOT NULL,
			message_id TEXT NOT NULL,
			ordinal    INTEGER NOT NULL DEFAULT 0,
			path       TEXT NOT NULL,
			mime       TEXT NOT NULL DEFAULT '',
			filename   TEXT NOT NULL DEFAULT '',
			size       INTEGER NOT NULL DEFAULT 0,
			kind       TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (chat_id, message_id, ordinal)
		);
		INSERT INTO attachments_v12 (chat_id, message_id, ordinal, path, mime, filename, size, kind)
			SELECT chat_id, message_id, 0, path, mime, filename, size, kind FROM attachments;
		DROP TABLE attachments;
		ALTER TABLE attachments_v12 RENAME TO attachments;
	`); err != nil {
		return fmt.Errorf("migration 12: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("migration 12: %w", err)
	}
	return nil
}

func addLiveJID(db *sql.DB) error {
	has, err := hasColumn(db, "chats", "live_jid")
	if err != nil {
		return err
	}
	if !has {
		if _, err := db.Exec(`ALTER TABLE chats ADD COLUMN live_jid TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add chats.live_jid: %w", err)
		}
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS chats_live_jid ON chats(live_jid)`); err != nil {
		return fmt.Errorf("index chats.live_jid: %w", err)
	}
	return nil
}

func addFoldedText(db *sql.DB) error {
	has, err := hasColumn(db, "messages", "text_folded")
	if err != nil {
		return err
	}
	if !has {
		if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN text_folded TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add messages.text_folded: %w", err)
		}
	}
	return backfillFolded(db)
}

type foldedRow struct {
	rowid  int64
	folded string
}

// backfillFolded folds messages written before the column existed. Rows are
// read in batches and written after the cursor is closed, because the pool has
// a single connection.
func backfillFolded(db *sql.DB) error {
	const batch = 500
	var last int64
	for {
		rows, err := db.Query(`SELECT rowid, text FROM messages WHERE rowid > ? ORDER BY rowid LIMIT ?`, last, batch)
		if err != nil {
			return fmt.Errorf("read messages to fold: %w", err)
		}
		var todo []foldedRow
		for rows.Next() {
			var row foldedRow
			var text string
			if err = rows.Scan(&row.rowid, &text); err != nil {
				rows.Close()
				return err
			}
			row.folded = Fold(text)
			todo = append(todo, row)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(todo) == 0 {
			return nil
		}
		if err = updateFolded(db, todo); err != nil {
			return err
		}
		last = todo[len(todo)-1].rowid
	}
}

func updateFolded(db *sql.DB, todo []foldedRow) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`UPDATE messages SET text_folded = ? WHERE rowid = ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range todo {
		if _, err = stmt.Exec(row.folded, row.rowid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// initFTS reports whether search can use the trigram index. A plain build of
// mattn/go-sqlite3 has no FTS5, so creating the index fails; that is not an
// error, search just falls back to text_folded. A database that already has the
// index cannot be opened by such a build, because the triggers would break
// every write.
func initFTS(db *sql.DB) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	exists, err := hasTable(tx, "messages_fts")
	if err != nil {
		return false, err
	}
	hadIndex := exists
	if exists {
		folded, err := hasColumn(tx, "messages_fts", "text_folded")
		if err != nil {
			if isNoFTS(err) {
				return false, ErrNoFTS5
			}
			return false, fmt.Errorf("fts: %w", err)
		}
		if !folded {
			// Replace the legacy raw-text index atomically with its triggers.
			if _, err = tx.Exec(`
				DROP TRIGGER IF EXISTS messages_ai;
				DROP TRIGGER IF EXISTS messages_ad;
				DROP TRIGGER IF EXISTS messages_au;
				DROP TABLE messages_fts;`); err != nil {
				return false, fmt.Errorf("fts upgrade: %w", err)
			}
			exists = false
		}
	}
	if _, err = tx.Exec(ftsSchema); err != nil {
		if isNoFTS(err) && !hadIndex {
			return false, nil
		}
		return false, fmt.Errorf("fts: %w", err)
	}
	rebuild := !exists
	if exists {
		rebuild, err = ftsIndexBehind(tx)
		if err != nil {
			return false, err
		}
	}
	if rebuild {
		// The index is external content: messages written before it existed are
		// absent until it is rebuilt.
		if _, err = tx.Exec(`INSERT INTO messages_fts(messages_fts) VALUES('rebuild')`); err != nil {
			return false, fmt.Errorf("fts rebuild: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("fts commit: %w", err)
	}
	return true, nil
}

// ftsIndexBehind reports whether messages_fts is missing a message or still
// indexes a message that is gone. A plain SELECT on this external-content
// index reads the messages table, and a bare integrity-check skips that table
// unless its rank argument is set. That check tokenizes every message. The
// docsize shadow table has one row per indexed message, which is enough to
// notice a rebuild that never finished.
func ftsIndexBehind(db *sql.Tx) (bool, error) {
	var messages, indexed int
	if err := db.QueryRow(`SELECT count(*) FROM messages`).Scan(&messages); err != nil {
		return false, fmt.Errorf("fts: %w", err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM messages_fts_docsize`).Scan(&indexed); err != nil {
		return false, fmt.Errorf("fts: %w", err)
	}
	return messages != indexed, nil
}

func hasColumn(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, table, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid      int
			name     string
			kind     string
			notNull  int
			defaultV any
			primaryK int
		)
		if err = rows.Scan(&cid, &name, &kind, &notNull, &defaultV, &primaryK); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func hasTable(db interface {
	QueryRow(string, ...any) *sql.Row
}, name string) (bool, error) {
	var found int
	err := db.QueryRow(`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// isNoFTS matches the two errors SQLite returns when the driver was built
// without FTS5 or without the trigram tokenizer.
func isNoFTS(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no such module: fts5") || strings.Contains(msg, "no such tokenizer: trigram")
}

// CurrentSchemaVersion is the schema version this binary writes.
const CurrentSchemaVersion = schemaVersion

func migrateIdentityAndMedia(db *sql.DB) error {
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = addIdentityTables(tx); err != nil {
		return fmt.Errorf("aliases: %w", err)
	}
	if err = addFactProposals(tx); err != nil {
		return fmt.Errorf("fact proposals: %w", err)
	}
	if err = addAttachmentDimensions(tx); err != nil {
		return fmt.Errorf("attachment dimensions: %w", err)
	}
	if _, err = repairLiveChats(ctx, tx); err != nil {
		return fmt.Errorf("repair live chats: %w", err)
	}
	if err = reclassifyOther(ctx, tx); err != nil {
		return fmt.Errorf("reclassify: %w", err)
	}
	return tx.Commit()
}

// reclassifyOther re-reads messages the old vocabulary tagged other. A label
// that was already set to something else is kept.
func reclassifyOther(ctx context.Context, tx *sql.Tx) error {
	classify := intent.Rule()
	rows, err := tx.QueryContext(ctx, `SELECT rowid, text FROM messages WHERE intent = ? AND text != ''`, intent.Other)
	if err != nil {
		return err
	}
	type change struct {
		id    int64
		label string
	}
	var changes []change
	for rows.Next() {
		var id int64
		var text string
		if err = rows.Scan(&id, &text); err != nil {
			rows.Close()
			return err
		}
		if label := classify.Classify(text); label != intent.Other && intent.Valid(label) {
			changes = append(changes, change{id, label})
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range changes {
		if _, err = tx.ExecContext(ctx, `UPDATE messages SET intent = ? WHERE rowid = ?`, c.label, c.id); err != nil {
			return err
		}
	}
	return nil
}
