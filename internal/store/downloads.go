package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Download states. A pending row is waiting for its next attempt. done means
// the files are in attachments. failed and expired are final until
// RequeueDownloads resets them; their payload is cleared after
// PayloadRetention.
const (
	DownloadPending = "pending"
	DownloadDone    = "done"
	DownloadFailed  = "failed"
	DownloadExpired = "expired"
)

// MediaDownload is one live media message whose files are, or were, being
// fetched. Payload is what the downloader needs to fetch the files again
// (encrypted media keys or signed URLs). It is cleared once the files are
// saved and must never be logged. Version goes up each time the stored files
// change (files added, or fresher URLs); an attempt only finishes or fails the
// row for the version it downloaded.
type MediaDownload struct {
	ChatID      string
	MessageID   string
	Source      string
	Payload     []byte
	State       string
	Attempts    int
	LastError   string
	NextAttempt int64
	Created     int64
	Updated     int64
	Version     int64
}

// addMediaDownloads is migration 17: the persisted download queue. It creates
// an empty table and does not touch existing rows. The version column is
// added when a table from an earlier build of this migration lacks it.
func addMediaDownloads(db *sql.DB) error {
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS media_downloads (
			chat_id      TEXT NOT NULL,
			message_id   TEXT NOT NULL,
			source       TEXT NOT NULL,
			payload      BLOB NOT NULL,
			state        TEXT NOT NULL DEFAULT 'pending',
			attempts     INTEGER NOT NULL DEFAULT 0,
			last_error   TEXT NOT NULL DEFAULT '',
			next_attempt INTEGER NOT NULL DEFAULT 0,
			created_at   INTEGER NOT NULL,
			updated_at   INTEGER NOT NULL,
			version      INTEGER NOT NULL DEFAULT 1,
			PRIMARY KEY (chat_id, message_id)
		);
		CREATE INDEX IF NOT EXISTS media_downloads_due ON media_downloads(state, next_attempt);
	`); err != nil {
		return fmt.Errorf("migration 17: %w", err)
	}
	has, err := hasColumn(db, "media_downloads", "version")
	if err != nil {
		return fmt.Errorf("migration 17: %w", err)
	}
	if !has {
		if _, err = db.Exec(`ALTER TABLE media_downloads ADD COLUMN version INTEGER NOT NULL DEFAULT 1`); err != nil {
			return fmt.Errorf("migration 17: add media_downloads.version: %w", err)
		}
	}
	return nil
}

// payloadSealed is the SQL condition for a row whose payload must not be
// written again: a failed or expired download whose payload was cleared, or
// whose last change is older than PayloadRetention (the ? is that cutoff, in
// milliseconds). Writing it again would bring back keys or URLs that the
// retention purge removed, or is about to.
const payloadSealed = `(state IN ('failed', 'expired') AND (length(payload) = 0 OR updated_at < ?))`

// sealed is payloadSealed for a row in hand.
func (d MediaDownload) sealed(cutoff int64) bool {
	return (d.State == DownloadFailed || d.State == DownloadExpired) && (len(d.Payload) == 0 || d.Updated < cutoff)
}

func retentionCutoff(now time.Time) int64 {
	return now.Add(-PayloadRetention).UnixMilli()
}

// QueueDownload records a download before the event is acknowledged and
// reports whether the caller should start the first attempt now.
//
// A new message is inserted pending, with next as the time the retry loop may
// first pick it up (the caller starts the first attempt itself), and started
// is true. A message seen again (a redelivery, or the inbox replayed on every
// start) never restarts work: a done row is left alone, and any other row only
// gets the newer payload, since a fresher URL may work where an old one has
// expired. Its state, attempt count and schedule stay as they are; only
// RequeueDownloads (mezzenger retry-media) makes a failed or expired row due
// again. updated_at is kept too, so the payload retention window keeps
// counting from the failure. A failed or expired row past that window, or
// whose payload was already cleared, is not written at all, so a replay does
// not bring its keys or URLs back.
func (s *Store) QueueDownload(ctx context.Context, chatID, messageID, source string, payload []byte, next int64) (started bool, err error) {
	if chatID == "" || messageID == "" || len(payload) == 0 {
		return false, errors.New("store: download needs a chat, a message and a payload")
	}
	now := time.Now()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO media_downloads (chat_id, message_id, source, payload, state, next_attempt, created_at, updated_at, version)
		VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, 1)
		ON CONFLICT(chat_id, message_id) DO NOTHING`,
		chatID, messageID, source, payload, next, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return true, nil
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE media_downloads SET source = ?, payload = ?
		WHERE chat_id = ? AND message_id = ? AND state != 'done' AND NOT `+payloadSealed,
		source, payload, chatID, messageID, retentionCutoff(now))
	return false, err
}

// DownloadMerge decides what a message seen again does to its download row.
// cur is nil when no row exists. It returns the payload to store (empty
// leaves the row as it is) and whether the payload gained files.
type DownloadMerge func(cur *MediaDownload) (payload []byte, added bool, err error)

// MergeDownload is QueueDownload for a message whose files can arrive in
// parts (the inbox can send an album's files in separate tables). In one
// transaction it reads the row and lets merge combine the stored payload with
// the new files.
//
// A new row is inserted pending at version 1 and started is true. When merge
// adds files, the version goes up and the row becomes pending again, due at
// next, with attempts and the last error reset, even when it was done; started
// is true and the caller starts an attempt for the returned version. An
// attempt for an older version can then neither finish nor fail the row (see
// FinishDownload). When merge only refreshes the payload (fresher URLs for the
// same files), the version goes up too, so an attempt still using the old
// URLs cannot mark the row expired; a pending or expired row becomes pending,
// due at next, and started is true so the caller starts an attempt with the
// new URLs (an expired row also gets a fresh attempt count). A failed row only
// keeps the new payload, with its state, attempts and updated_at as they are.
// A payload equal to the stored one, or a done row, is not touched. A failed
// or expired row past the payload retention window, or whose payload was
// cleared, is not passed to merge and is left alone: its keys and URLs stay
// deleted.
func (s *Store) MergeDownload(ctx context.Context, chatID, messageID, source string, next int64, merge DownloadMerge) (started bool, version int64, err error) {
	if chatID == "" || messageID == "" || merge == nil {
		return false, 0, errors.New("store: download needs a chat, a message and a merge")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now()
	var cur *MediaDownload
	d, err := scanDownload(tx.QueryRowContext(ctx, `
		SELECT `+downloadColumns+` FROM media_downloads WHERE chat_id = ? AND message_id = ?`, chatID, messageID))
	switch {
	case err == nil:
		if d.sealed(retentionCutoff(now)) {
			return false, d.Version, nil
		}
		cur = &d
	case !errors.Is(err, sql.ErrNoRows):
		return false, 0, err
	}
	payload, added, err := merge(cur)
	if err != nil || len(payload) == 0 {
		return false, d.Version, err
	}
	switch {
	case cur == nil:
		_, err = tx.ExecContext(ctx, `
			INSERT INTO media_downloads (chat_id, message_id, source, payload, state, next_attempt, created_at, updated_at, version)
			VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, 1)`,
			chatID, messageID, source, payload, next, now.UnixMilli(), now.UnixMilli())
		started, version = true, 1
	case added:
		_, err = tx.ExecContext(ctx, `
			UPDATE media_downloads SET source = ?, payload = ?, state = 'pending', attempts = 0, last_error = '',
				next_attempt = ?, updated_at = ?, version = version + 1
			WHERE chat_id = ? AND message_id = ?`,
			source, payload, next, now.UnixMilli(), chatID, messageID)
		started, version = true, cur.Version+1
	case cur.State == DownloadDone:
		return false, cur.Version, nil
	case bytes.Equal(payload, cur.Payload):
		return false, cur.Version, nil
	case cur.State == DownloadPending || cur.State == DownloadExpired:
		// Fresher URLs for the same files. The version goes up, so an
		// attempt still running with the old URLs cannot mark the row
		// expired, and an attempt with the new URLs starts now. An expired
		// row gets a fresh attempt count: its old links are what expired.
		_, err = tx.ExecContext(ctx, `
			UPDATE media_downloads SET source = ?, payload = ?, state = 'pending', next_attempt = ?,
				attempts = CASE WHEN state = 'expired' THEN 0 ELSE attempts END,
				updated_at = ?, version = version + 1
			WHERE chat_id = ? AND message_id = ?`,
			source, payload, next, now.UnixMilli(), chatID, messageID)
		started, version = true, cur.Version+1
	default:
		// A failed row (a file too large, a bad hash) is not retried by a
		// fresher URL; it only keeps the newer payload for retry-media. The
		// version still goes up, since the stored descriptors changed.
		_, err = tx.ExecContext(ctx, `
			UPDATE media_downloads SET source = ?, payload = ?, version = version + 1 WHERE chat_id = ? AND message_id = ?`,
			source, payload, chatID, messageID)
		version = cur.Version + 1
	}
	if err != nil {
		return false, 0, err
	}
	if err = tx.Commit(); err != nil {
		return false, 0, err
	}
	return started, version, nil
}

const downloadColumns = `chat_id, message_id, source, payload, state, attempts, last_error, next_attempt, created_at, updated_at, version`

func scanDownload(sc scanner) (MediaDownload, error) {
	var d MediaDownload
	err := sc.Scan(&d.ChatID, &d.MessageID, &d.Source, &d.Payload, &d.State, &d.Attempts, &d.LastError, &d.NextAttempt, &d.Created, &d.Updated, &d.Version)
	return d, err
}

// DueDownloads returns pending downloads whose next attempt is at or before
// now (milliseconds), oldest first.
func (s *Store) DueDownloads(ctx context.Context, now int64, limit int) ([]MediaDownload, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+downloadColumns+` FROM media_downloads
		WHERE state = 'pending' AND next_attempt <= ?
		ORDER BY next_attempt, created_at LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MediaDownload
	for rows.Next() {
		d, err := scanDownload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// NextDownloadDue returns the earliest next attempt of a pending download, or
// 0 when nothing is pending.
func (s *Store) NextDownloadDue(ctx context.Context) (int64, error) {
	var next sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MIN(next_attempt) FROM media_downloads WHERE state = 'pending'`).Scan(&next)
	return next.Int64, err
}

// Download returns one download row. ErrNotFound means none was recorded.
func (s *Store) Download(ctx context.Context, chatID, messageID string) (MediaDownload, error) {
	d, err := scanDownload(s.db.QueryRowContext(ctx, `
		SELECT `+downloadColumns+` FROM media_downloads WHERE chat_id = ? AND message_id = ?`, chatID, messageID))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

// LeaseDownload pushes a pending download's next attempt to until while it
// runs, so the retry loop does not start it twice. It is not an attempt.
func (s *Store) LeaseDownload(ctx context.Context, chatID, messageID string, until int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE media_downloads SET next_attempt = ? WHERE chat_id = ? AND message_id = ? AND state = 'pending'`,
		until, chatID, messageID)
	return err
}

// FinishDownload marks a download done and drops its payload, so media keys
// and signed URLs are not kept once the files are saved. version is the
// payload version the attempt downloaded: when files were added since, the
// row stays pending for the attempt that fetches them, and ok is false.
func (s *Store) FinishDownload(ctx context.Context, chatID, messageID string, version int64) (ok bool, err error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE media_downloads SET state = 'done', payload = x'', last_error = '',
			attempts = attempts + 1, updated_at = ?
		WHERE chat_id = ? AND message_id = ? AND version = ?`, time.Now().UnixMilli(), chatID, messageID, version)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FailDownload records a failed attempt of payload version. state is pending
// (retry at next), failed or expired. reason must not hold keys or URLs. A
// done row, or one whose files changed since the attempt began, is left
// alone, and ok is false.
func (s *Store) FailDownload(ctx context.Context, chatID, messageID string, version int64, state, reason string, next int64) (ok bool, err error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE media_downloads SET state = ?, last_error = ?, next_attempt = ?,
			attempts = attempts + 1, updated_at = ?
		WHERE chat_id = ? AND message_id = ? AND version = ? AND state != 'done'`,
		state, reason, next, time.Now().UnixMilli(), chatID, messageID, version)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RequeueDownloads makes failed downloads due again with a fresh attempt
// count. withExpired also retries the ones whose link had expired. Rows whose
// payload was already cleared (see ClearStalePayloads) cannot be fetched and
// stay as they are. It returns how many rows were reset.
func (s *Store) RequeueDownloads(ctx context.Context, withExpired bool) (int64, error) {
	states := `('failed')`
	if withExpired {
		states = `('failed', 'expired')`
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE media_downloads SET state = 'pending', attempts = 0, next_attempt = 0, updated_at = ?
		WHERE length(payload) > 0 AND state IN `+states, time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PayloadRetention is how long a failed or expired download keeps its media
// keys or signed URLs. After that they are cleared and retry-media can no
// longer fetch it.
const PayloadRetention = 7 * 24 * time.Hour

// ClearStalePayloads drops the media keys and URLs of failed and expired
// downloads whose last change is older than before (milliseconds). It
// returns how many rows were cleared.
func (s *Store) ClearStalePayloads(ctx context.Context, before int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE media_downloads SET payload = x''
		WHERE state IN ('failed', 'expired') AND updated_at < ? AND length(payload) > 0`, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DownloadCounts returns how many downloads are in each state.
func (s *Store) DownloadCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM media_downloads GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[state] = n
	}
	return out, rows.Err()
}

// MediaGap is a group of live media messages that have no stored file and no
// download record, so nothing can fetch them again: they arrived while a
// build without the persisted download queue was running and its single
// attempt failed. Day is YYYY-MM-DD in loc.
type MediaGap struct {
	ChatID   string
	ChatName string
	Day      string
	Messages int
}

// MediaGaps lists live media messages without a file or a download record,
// by chat and day, newest day first. Export messages are left out: the export
// never had their files.
func (s *Store) MediaGaps(ctx context.Context, loc *time.Location) ([]MediaGap, error) {
	if loc == nil {
		loc = time.Local
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.chat_id, COALESCE(c.name, ''), m.ts
		FROM messages m
		LEFT JOIN chats c ON c.id = m.chat_id
		WHERE m.kind = 'media'
			AND m.id GLOB '[0-9]*' AND NOT m.id GLOB '*[^0-9]*'
			AND NOT EXISTS (SELECT 1 FROM attachments a WHERE a.chat_id = m.chat_id AND a.message_id = m.id)
			AND NOT EXISTS (SELECT 1 FROM media_downloads d WHERE d.chat_id = m.chat_id AND d.message_id = m.id)
		ORDER BY m.ts DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MediaGap
	index := map[[2]string]int{}
	for rows.Next() {
		var chatID, name string
		var ts int64
		if err := rows.Scan(&chatID, &name, &ts); err != nil {
			return nil, err
		}
		day := time.UnixMilli(ts).In(loc).Format("2006-01-02")
		key := [2]string{chatID, day}
		if i, ok := index[key]; ok {
			out[i].Messages++
			continue
		}
		index[key] = len(out)
		out = append(out, MediaGap{ChatID: chatID, ChatName: name, Day: day, Messages: 1})
	}
	return out, rows.Err()
}
