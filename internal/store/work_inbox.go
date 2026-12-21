package store

import (
	"context"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

type ReplyCandidate struct {
	Message
	ChatName string
}

// ReplyCandidates finds one recent question or explicit request per direct
// conversation, after its latest outgoing message. Reading is independent
// of replying. A subsequent courtesy message does not clear an open question.
func (s *Store) ReplyCandidates(ctx context.Context, since int64, limit int) ([]ReplyCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+prefixedColumns("m.", messageColumns)+`,
			COALESCE(NULLIF(c.name, ''), ct.name, '')
		FROM chats c
		LEFT JOIN contacts ct ON ct.id = c.id
		LEFT JOIN messages r ON r.rowid = (
			SELECT rowid FROM messages
			WHERE chat_id = c.id AND from_me = 1 AND ts >= ?1
				AND kind NOT IN ('system', 'unsent')
			ORDER BY ts DESC, id DESC LIMIT 1)
		JOIN messages m ON m.rowid = (
			SELECT rowid FROM messages
			WHERE chat_id = c.id AND from_me = 0 AND ts >= ?1
				AND kind = 'text' AND text != '' AND intent != ?2
				AND (instr(text, '?') > 0 OR intent IN (?3, ?4))
				AND (r.rowid IS NULL OR (ts, id) > (r.ts, r.id))
			ORDER BY ts DESC, id DESC LIMIT 1)
		WHERE c.kind = 'individual'
		ORDER BY m.ts ASC, m.chat_id ASC, m.id ASC
		LIMIT ?5`, since, intent.Spam, intent.Adoption, intent.Price, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []ReplyCandidate
	for rows.Next() {
		var row ReplyCandidate
		if err := rows.Scan(&row.ChatID, &row.ID, &row.SenderID, &row.FromMe, &row.TS,
			&row.Text, &row.Kind, &row.EditedTS, &row.Intent, &row.ChatName); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
