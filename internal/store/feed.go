package store

import (
	"context"
	"strings"
)

// FeedPosition is a cursor from a previous release. Old checkpoints are
// compared by message time within the history that predates the upgrade.
type FeedPosition struct {
	TS     int64
	ChatID string
	ID     string
}

// FeedCursor is an exclusive lower bound. Arrival is nil before the first
// call or when the client is upgrading a timestamp cursor. Zero is a valid
// arrival checkpoint for an empty archive.
type FeedCursor struct {
	Arrival *int64
	Legacy  *FeedPosition
}

type FeedMessage struct {
	Message
	Sequence int64
}

type FeedPage struct {
	Messages []FeedMessage
	// Checkpoint is used for the initial page or an exhausted legacy cursor.
	Checkpoint int64
}

// Feed bootstraps with the latest messages by message time. With a cursor it
// walks messages in the order they were saved, including late arrivals.
func (s *Store) Feed(ctx context.Context, after FeedCursor, messageIntent string, limit int) (FeedPage, error) {
	var page FeedPage
	bootstrap := after.Arrival == nil && after.Legacy == nil
	if after.Arrival == nil {
		// Capture the checkpoint before reading the page. A concurrent insert
		// after this read will be picked up by the next poll.
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM feed_arrivals`).Scan(&page.Checkpoint); err != nil {
			return FeedPage{}, err
		}
	}

	var where []string
	var args []any
	order := "a.seq ASC"
	switch {
	case bootstrap:
		where = append(where, "a.seq <= ?")
		args = append(args, page.Checkpoint)
		order = "m.ts DESC, m.chat_id DESC, m.id DESC"
	case after.Arrival != nil:
		where = append(where, "a.seq > ?")
		args = append(args, *after.Arrival)
	default:
		// All writes after the upgrade are new for an old cursor, regardless
		// of message time. The fallback still works if its anchor was deleted.
		where = append(where, `(a.seq > (SELECT legacy_feed_max FROM workflow_state WHERE id = 1)
			OR (m.ts, m.chat_id, m.id) > (?, ?, ?))`)
		args = append(args, after.Legacy.TS, after.Legacy.ChatID, after.Legacy.ID)
	}
	if messageIntent != "" {
		column := "a.intent"
		if bootstrap {
			column = "m.intent" // Let SQLite use the chronological intent index.
		}
		where = append(where, column+" = ?")
		args = append(args, messageIntent)
	}
	args = append(args, clampLimit(limit))
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+prefixedColumns("m.", messageColumns)+`, a.seq
		FROM feed_arrivals a
		JOIN messages m ON m.chat_id = a.chat_id AND m.id = a.message_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY `+order+` LIMIT ?`, args...)
	if err != nil {
		return FeedPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var row FeedMessage
		if err := rows.Scan(&row.ChatID, &row.ID, &row.SenderID, &row.FromMe, &row.TS,
			&row.Text, &row.Kind, &row.EditedTS, &row.Intent, &row.Sequence); err != nil {
			return FeedPage{}, err
		}
		page.Messages = append(page.Messages, row)
	}
	if err := rows.Err(); err != nil {
		return FeedPage{}, err
	}
	if bootstrap {
		for i, j := 0, len(page.Messages)-1; i < j; i, j = i+1, j-1 {
			page.Messages[i], page.Messages[j] = page.Messages[j], page.Messages[i]
		}
	}
	return page, nil
}
