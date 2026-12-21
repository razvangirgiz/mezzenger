package store

import (
	"context"
	"errors"
)

// MemoryText is a minimal, direct-chat text record for the private local
// indexer. Keep this transport independent of the public MCP tools.
type MemoryText struct {
	Chat string `json:"chat_id"`
	Name string `json:"chat_name"`
	ID   string `json:"message_id"`
	TS   int64  `json:"ts_ms"`
	Me   bool   `json:"from_me"`
	Text string `json:"text"`
}

type MemorySlice struct {
	Rows   []MemoryText `json:"rows"`
	Capped bool         `json:"capped"`
}

// ReadMemory returns only after snapshot consistency and visibility checks.
// The indexer calls it again for every search. An index is never authority.
func (r *ArchiveReader) ReadMemory(ctx context.Context, since, until int64) (MemorySlice, error) {
	if since < 0 || (until != 0 && until <= since) {
		return MemorySlice{}, errors.New("invalid interval")
	}
	out := MemorySlice{Rows: []MemoryText{}}
	err := r.Read(ctx, func(s *Store) error {
		rules, err := s.ArchiveVisibility(ctx)
		if err != nil {
			return err
		}
		where := []string{"c.kind='individual'", "m.kind='text'", "m.ts >= ?"}
		args := []any{since}
		if until > 0 {
			where = append(where, "m.ts < ?")
			args = append(args, until)
		}
		where, args = excludeSearchRows(where, args, rules.PrivateChats, rules.PrivateContacts)
		rows, err := s.db.QueryContext(ctx, `SELECT m.chat_id,substr(c.name,1,120),m.id,m.ts,m.from_me,substr(CAST(m.text AS BLOB),1,65537)
FROM messages m JOIN chats c ON c.id=m.chat_id`+searchWhere(where)+" ORDER BY m.ts DESC, m.chat_id DESC, m.id DESC LIMIT 50001", args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		scanned, size := 0, 0
		for rows.Next() {
			var row MemoryText
			if err := rows.Scan(&row.Chat, &row.Name, &row.ID, &row.TS, &row.Me, &row.Text); err != nil {
				return err
			}
			scanned++
			size += len(row.Text) + len(row.Chat) + len(row.ID) + len(row.Name)
			if scanned > 50000 || size > 32<<20 {
				out.Capped = true
				break
			}
			if len(row.Text) > 65536 {
				out.Capped = true
				continue
			}
			if row.Text != "" {
				out.Rows = append(out.Rows, row)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return MemorySlice{}, err
	}
	return out, nil
}
