package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The webhook outbox holds what the live owner still has to post to
// MEZZENGER_WEBHOOK_URL. A message event is written in the transaction that
// stores the message, so a crash between storing and posting loses nothing.
// The payload is built when the row is posted, from the archive as it is
// then: an edit shows the new text, and an unsent message is not posted.
// Like the workflow tables, these are additive: older binaries ignore them.

// Webhook event names, as MEZZENGER_WEBHOOK_EVENTS spells them.
const (
	WebhookMessageReceived = "message_received"
	WebhookMessageSent     = "message_sent"
	WebhookLive            = "live"
)

// webhookSentHold delays a message_sent event, so that when Messenger hands
// back a message send_message is still recording, the send cancels the event
// before it is posted (UpsertSentByTool).
const webhookSentHold = 5 * time.Second

// WebhookMaxAge is how long an event may wait. A message older than this when
// it is stored (a late inbox snapshot) is not announced, and an event still
// failing this long after it was written is given up.
const WebhookMaxAge = 24 * time.Hour

const webhookSchema = `
CREATE TABLE IF NOT EXISTS webhook_outbox (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	event      TEXT NOT NULL,
	arrival    INTEGER NOT NULL DEFAULT 0,
	body       TEXT NOT NULL DEFAULT '',
	created_ms INTEGER NOT NULL,
	attempts   INTEGER NOT NULL DEFAULT 0,
	next_ms    INTEGER NOT NULL,
	tried_ms   INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS webhook_outbox_due ON webhook_outbox(next_ms, id);
CREATE TABLE IF NOT EXISTS webhook_state (
	id            INTEGER PRIMARY KEY CHECK (id = 1),
	delivered     INTEGER NOT NULL DEFAULT 0,
	failed        INTEGER NOT NULL DEFAULT 0,
	last_ok_ms    INTEGER NOT NULL DEFAULT 0,
	last_error    TEXT NOT NULL DEFAULT '',
	last_error_ms INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO webhook_state (id) VALUES (1);
`

func initWebhookSchema(db *sql.DB) error {
	ready, err := hasTable(db, "webhook_state")
	if err != nil || ready {
		return err
	}
	if _, err = db.Exec(webhookSchema); err != nil {
		return fmt.Errorf("initialize webhook outbox: %w", err)
	}
	return nil
}

// EnableWebhook makes this process write outbox rows for the named events.
// Only the live owner calls it, before live starts storing messages. Nil or
// empty turns it off.
func (s *Store) EnableWebhook(events []string) {
	on := map[string]bool{}
	for _, e := range events {
		on[e] = true
	}
	s.hookMu.Lock()
	s.hookEvents = on
	s.hookMu.Unlock()
}

func (s *Store) webhookEvent(name string) bool {
	s.hookMu.RLock()
	defer s.hookMu.RUnlock()
	return s.hookEvents[name]
}

// WebhookWake fires after a commit that wrote an outbox row.
func (s *Store) WebhookWake() <-chan struct{} { return s.hookWake }

func (s *Store) wakeWebhook() {
	select {
	case s.hookWake <- struct{}{}:
	default:
	}
}

// UpsertLiveMessages stores messages that just arrived from Messenger. A
// message that is new to the archive is also written to the webhook outbox
// when this process announces its event: message_received for other people,
// message_sent for the owner's own messages from another device. Messages
// Mezzenger sent itself go through UpsertMessages and are not announced.
func (s *Store) UpsertLiveMessages(ctx context.Context, msgs []Message) error {
	received, sent := s.webhookEvent(WebhookMessageReceived), s.webhookEvent(WebhookMessageSent)
	if !received && !sent {
		return s.upsertMessagesRequireChats(ctx, msgs, nil)
	}
	wrote := false
	err := s.upsertMessagesRequireChats(ctx, msgs, func(tx *sql.Tx, before int64) error {
		now := time.Now().UnixMilli()
		res, err := tx.ExecContext(ctx, `
			INSERT INTO webhook_outbox (event, arrival, created_ms, next_ms)
			SELECT CASE WHEN m.from_me THEN ? ELSE ? END, a.seq, ?,
				CASE WHEN m.from_me THEN ? ELSE ? END
			FROM feed_arrivals a
			JOIN messages m ON m.chat_id = a.chat_id AND m.id = a.message_id
			WHERE a.seq > ? AND m.ts >= ?
				AND CASE WHEN m.from_me THEN ? ELSE ? END
			ORDER BY a.seq`,
			WebhookMessageSent, WebhookMessageReceived, now, now+webhookSentHold.Milliseconds(), now,
			before, now-WebhookMaxAge.Milliseconds(), sent, received)
		if err != nil {
			return fmt.Errorf("webhook outbox: %w", err)
		}
		n, _ := res.RowsAffected()
		wrote = n > 0
		return nil
	})
	if err == nil && wrote {
		s.wakeWebhook()
	}
	return err
}

// UpsertUnannouncedLiveMessages stores live messages that must not enter the
// webhook outbox, while keeping the same existing-chat invariant as live
// traffic. It is used for history that predates the announcement boundary.
func (s *Store) UpsertUnannouncedLiveMessages(ctx context.Context, msgs []Message) error {
	return s.upsertMessagesRequireChats(ctx, msgs, nil)
}

// UpsertSentByTool stores messages send_message just sent. A message_sent
// event already waiting for one of them, because Messenger handed the message
// back before this call, is removed: Mezzenger's own sends are never posted.
func (s *Store) UpsertSentByTool(ctx context.Context, msgs []Message) error {
	return s.upsertMessages(ctx, msgs, func(tx *sql.Tx, _ int64) error {
		for _, m := range msgs {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM webhook_outbox WHERE event = ? AND arrival IN (
					SELECT seq FROM feed_arrivals WHERE chat_id = ? AND message_id = ?)`,
				WebhookMessageSent, m.ChatID, m.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// EnqueueWebhookLive writes a live event: the session expired, or connected
// again after an expiry. It does nothing unless the event is announced.
func (s *Store) EnqueueWebhookLive(ctx context.Context, state, detail string) error {
	if !s.webhookEvent(WebhookLive) {
		return nil
	}
	body, err := json.Marshal(map[string]string{"state": state, "detail": detail})
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if _, err = s.db.ExecContext(ctx, `
		INSERT INTO webhook_outbox (event, body, created_ms, next_ms) VALUES (?, ?, ?, ?)`,
		WebhookLive, string(body), now, now); err != nil {
		return err
	}
	s.wakeWebhook()
	return nil
}

// WebhookRow is one waiting event.
type WebhookRow struct {
	ID        int64
	Event     string
	Arrival   int64
	Body      string
	CreatedMS int64
	Attempts  int
}

// WebhookDue returns events whose time has come, oldest first.
func (s *Store) WebhookDue(ctx context.Context, now int64, limit int) ([]WebhookRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, event, arrival, body, created_ms, attempts FROM webhook_outbox
		WHERE next_ms <= ? ORDER BY id LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebhookRow
	for rows.Next() {
		var r WebhookRow
		if err := rows.Scan(&r.ID, &r.Event, &r.Arrival, &r.Body, &r.CreatedMS, &r.Attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// WebhookNextDue is the earliest next attempt, or false when nothing waits.
func (s *Store) WebhookNextDue(ctx context.Context) (int64, bool, error) {
	var next sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(next_ms) FROM webhook_outbox`).Scan(&next); err != nil {
		return 0, false, err
	}
	return next.Int64, next.Valid, nil
}

// WebhookMessage is what a message event posts, read when it is posted.
type WebhookMessage struct {
	Message
	ChatName   string
	ChatKind   string
	SenderName string
	// SentByTool is a message that send_message wrote: never announced, so
	// a receiver that answers every POST cannot be made to answer itself.
	SentByTool bool
}

// WebhookMessageAt reads the message behind an outbox row. False means it is
// gone (unsent, or merged away), and the event is dropped.
func (s *Store) WebhookMessageAt(ctx context.Context, arrival int64) (WebhookMessage, bool, error) {
	var m WebhookMessage
	var edited sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT `+prefixedColumns("m.", messageColumns)+`,
			COALESCE(c.name, ''), COALESCE(c.kind, ''), COALESCE(p.name, ''),
			EXISTS (SELECT 1 FROM reply_drafts d WHERE d.sent_message_id = m.id
				OR (d.part_ids != '' AND instr(',' || d.part_ids || ',', ',' || m.id || ',') > 0))
		FROM feed_arrivals a
		JOIN messages m ON m.chat_id = a.chat_id AND m.id = a.message_id
		LEFT JOIN chats c ON c.id = m.chat_id
		LEFT JOIN contacts p ON p.id = m.sender_id
		WHERE a.seq = ?`, arrival).Scan(&m.ChatID, &m.ID, &m.SenderID, &m.FromMe, &m.TS,
		&m.Text, &m.Kind, &edited, &m.Intent, &m.ChatName, &m.ChatKind, &m.SenderName, &m.SentByTool)
	if errors.Is(err, sql.ErrNoRows) {
		return WebhookMessage{}, false, nil
	}
	if err != nil {
		return WebhookMessage{}, false, err
	}
	m.EditedTS = edited.Int64
	return m, true, nil
}

// WebhookChatTagged reports a direct chat with someone who carries tag. A
// received message is judged by its sender. The owner's own message is
// judged by the other participants: senderID is then the owner, who is left
// out, so a tag on the owner's own contact does not match every chat.
func (s *Store) WebhookChatTagged(ctx context.Context, chatID, senderID string, fromMe bool, tag string) (bool, error) {
	sender := s.CanonicalContactID(senderID)
	var hit bool
	var err error
	if !fromMe {
		err = s.db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM chats c JOIN contact_tags t ON t.contact_id = ? AND t.tag = ?
				WHERE c.id = ? AND c.kind = 'individual')`,
			sender, tag, chatID).Scan(&hit)
		return hit, err
	}
	err = s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM chats c
			JOIN chat_participants p ON p.chat_id = c.id AND p.contact_id != ?
			JOIN contact_tags t ON t.contact_id = p.contact_id AND t.tag = ?
			WHERE c.id = ? AND c.kind = 'individual')`,
		sender, tag, chatID).Scan(&hit)
	return hit, err
}

// WebhookDelivered removes a posted event and records the success.
func (s *Store) WebhookDelivered(ctx context.Context, id, now int64) error {
	return s.webhookFinish(ctx, id, `UPDATE webhook_state SET delivered = delivered + 1, last_ok_ms = ? WHERE id = 1`, now)
}

// WebhookFailed removes an event that will not be posted and keeps why.
func (s *Store) WebhookFailed(ctx context.Context, id, now int64, reason string) error {
	return s.webhookFinish(ctx, id, `
		UPDATE webhook_state SET failed = failed + 1, last_error = ?, last_error_ms = ? WHERE id = 1`, reason, now)
}

// WebhookDrop removes an event that has nothing left to post: the message is
// gone, or the chat filter leaves it out. It counts as neither.
func (s *Store) WebhookDrop(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM webhook_outbox WHERE id = ?`, id)
	return err
}

func (s *Store) webhookFinish(ctx context.Context, id int64, update string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM webhook_outbox WHERE id = ?`, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, update, args...); err != nil {
		return err
	}
	return tx.Commit()
}

// WebhookRetry schedules the next attempt of an event that failed.
func (s *Store) WebhookRetry(ctx context.Context, id int64, attempts int, next, now int64, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `
		UPDATE webhook_outbox SET attempts = ?, next_ms = ?, tried_ms = ?, last_error = ? WHERE id = ?`,
		attempts, next, now, reason, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `
		UPDATE webhook_state SET last_error = ?, last_error_ms = ? WHERE id = 1`, reason, now); err != nil {
		return err
	}
	return tx.Commit()
}

// WebhookRetryNow makes every event that failed and was last tried before
// cutoff due now: the receiver just answered, so the backlog goes without
// waiting out its backoff. An event never tried keeps its time, which is how
// message_sent is held back.
func (s *Store) WebhookRetryNow(ctx context.Context, now, cutoff int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE webhook_outbox SET next_ms = ?
		WHERE next_ms > ? AND attempts > 0 AND tried_ms <= ?`, now, now, cutoff)
	return err
}

// WebhookCancel removes waiting events whose kind is no longer announced. With
// no events, the webhook is off and everything waiting is removed.
func (s *Store) WebhookCancel(ctx context.Context, keep []string) (int64, error) {
	query := `DELETE FROM webhook_outbox`
	args := make([]any, len(keep))
	if len(keep) > 0 {
		query += ` WHERE event NOT IN (` + placeholders(len(keep)) + `)`
		for i, e := range keep {
			args[i] = e
		}
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// WebhookStatus is the outbox and the delivery record, for the overview and
// doctor.
type WebhookStatus struct {
	Waiting     int
	Delivered   int64
	Failed      int64
	LastOKMS    int64
	LastError   string
	LastErrorMS int64
}

func (s *Store) WebhookStatus(ctx context.Context) (WebhookStatus, error) {
	var st WebhookStatus
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_outbox`).Scan(&st.Waiting); err != nil {
		return st, err
	}
	err := s.db.QueryRowContext(ctx, `
		SELECT delivered, failed, last_ok_ms, last_error, last_error_ms FROM webhook_state WHERE id = 1`).
		Scan(&st.Delivered, &st.Failed, &st.LastOKMS, &st.LastError, &st.LastErrorMS)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return st, err
}
