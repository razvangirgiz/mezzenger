package store

import (
	"database/sql"
	"fmt"
)

// The workflow tables are an additive extension. Older binaries can still
// open the archive, and their message writes also run the feed triggers.
func initWorkflowSchema(db *sql.DB) error {
	ready, err := hasTable(db, "workflow_state")
	if err != nil || ready {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(workflowSchema); err != nil {
		return fmt.Errorf("initialize work inbox schema: %w", err)
	}
	return tx.Commit()
}

const workflowSchema = `
CREATE TABLE IF NOT EXISTS feed_arrivals (
	seq        INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id    TEXT NOT NULL,
	message_id TEXT NOT NULL,
	intent     TEXT NOT NULL,
	UNIQUE (chat_id, message_id),
	FOREIGN KEY (chat_id, message_id) REFERENCES messages(chat_id, id)
		ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS feed_arrivals_intent ON feed_arrivals(intent, seq);
CREATE TABLE IF NOT EXISTS reply_drafts (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	revision         INTEGER NOT NULL DEFAULT 1,
	chat_id          TEXT NOT NULL,
	text             TEXT NOT NULL,
	state            TEXT NOT NULL DEFAULT 'draft'
		CHECK (state IN ('draft', 'approved', 'sending', 'sent', 'uncertain')),
	approved_for     TEXT NOT NULL DEFAULT '',
	updated_ms       INTEGER NOT NULL,
	sent_message_id  TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS workflow_state (
	id              INTEGER PRIMARY KEY CHECK (id = 1),
	legacy_feed_max INTEGER NOT NULL
);

-- Initialize the positions of existing messages in the old cursor order.
-- A second process may have finished this while we waited for the write lock.
INSERT INTO feed_arrivals (chat_id, message_id, intent)
	SELECT chat_id, id, intent FROM messages
	WHERE NOT EXISTS (SELECT 1 FROM workflow_state WHERE id = 1)
	ORDER BY ts, chat_id, id;
INSERT OR IGNORE INTO workflow_state (id, legacy_feed_max)
	VALUES (1, (SELECT COALESCE(MAX(seq), 0) FROM feed_arrivals));

CREATE TRIGGER IF NOT EXISTS feed_arrivals_insert AFTER INSERT ON messages BEGIN
	INSERT INTO feed_arrivals (chat_id, message_id, intent) VALUES (new.chat_id, new.id, new.intent);
END;
CREATE TRIGGER IF NOT EXISTS feed_arrivals_intent_update AFTER UPDATE OF intent ON messages
WHEN old.intent IS NOT new.intent BEGIN
	UPDATE feed_arrivals SET intent = new.intent
	WHERE chat_id = new.chat_id AND message_id = new.id;
END;
`
