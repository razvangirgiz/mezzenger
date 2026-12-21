package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// Live chat repair. Two shapes of duplicate came from the live client:
//
//  1. A one-to-one Messenger thread stored as a group named
//     fb:live:group:<user id>@g.us. Lightspeed sends participant rows for
//     every thread, and the group code read any thread with participants as a
//     group. Those rows carry no messages; the real conversation lives in the
//     one-to-one chat whose fb_thread_key is that user id.
//  2. A real group stored twice: once by its roster as fb:live:group:<key>@g.us
//     and once by its messages as fb:live:thread:<key>.
//
// RepairLiveChats folds each duplicate into the chat that holds the
// conversation. It never deletes a message: rows are moved, and a row that
// already exists on the kept chat is the same message.

// ChatRepair is one chat folded into another.
type ChatRepair struct {
	From   string
	To     string
	Reason string
}

// RepairLiveChats runs the repair in one transaction.
func (s *Store) RepairLiveChats(ctx context.Context) ([]ChatRepair, error) {
	// Merges move messages and senders under the cached vectors.
	defer s.dropVectorCache()
	defer s.dropVisualCache()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out, err := repairLiveChats(ctx, tx)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func repairLiveChats(ctx context.Context, tx execQuerier) ([]ChatRepair, error) {
	own, err := ownContactIDs(ctx, tx)
	if err != nil {
		return nil, err
	}
	groups, err := liveGroupRows(ctx, tx)
	if err != nil {
		return nil, err
	}
	var out []ChatRepair
	for _, g := range groups {
		user := JIDUser(g.jid)
		key, convErr := strconv.ParseInt(user, 10, 64)
		if convErr != nil || key <= 0 {
			continue
		}
		oneToOne, err := looksOneToOne(ctx, tx, g.id, "fbp:"+user, own)
		if err != nil {
			return nil, err
		}
		if oneToOne {
			msgs, err := chatMessageCount(ctx, tx, g.id)
			if err != nil {
				return nil, err
			}
			if msgs > 0 {
				// A real group whose id happens to match a member. Leave it.
				continue
			}
			to, err := oneToOneTarget(ctx, tx, key, g.id)
			if err != nil {
				return nil, err
			}
			if err = mergeChat(ctx, tx, g.id, to, true); err != nil {
				return nil, err
			}
			out = append(out, ChatRepair{From: g.id, To: to, Reason: "one-to-one thread stored as a group"})
			continue
		}
		var twin string
		err = tx.QueryRowContext(ctx, `SELECT id FROM chats WHERE fb_thread_key = ? AND id != ? AND kind = 'group'`, key, g.id).Scan(&twin)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err = mergeChat(ctx, tx, g.id, twin, false); err != nil {
			return nil, err
		}
		out = append(out, ChatRepair{From: g.id, To: twin, Reason: "group stored by roster and by messages"})
	}
	return out, nil
}

type liveGroupRow struct {
	id  string
	jid string
}

func liveGroupRows(ctx context.Context, q execQuerier) ([]liveGroupRow, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, live_jid FROM chats
		WHERE kind = 'group' AND live_jid LIKE '%@g.us' AND id LIKE 'fb:live:group:%'
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []liveGroupRow
	for rows.Next() {
		var g liveGroupRow
		if err = rows.Scan(&g.id, &g.jid); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// looksOneToOne reports whether a stored "group" holds only the user whose id
// is its key, plus at most the account owner.
func looksOneToOne(ctx context.Context, q execQuerier, chatID, keyContact string, own map[string]bool) (bool, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT contact_id FROM chat_participants WHERE chat_id = ?
		UNION
		SELECT contact_id FROM group_members WHERE chat_id = ?`, chatID, chatID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	hasKey := false
	others := 0
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return false, err
		}
		switch {
		case id == keyContact:
			hasKey = true
		case own[id]:
		default:
			others++
		}
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	return hasKey && others == 0, nil
}

func chatMessageCount(ctx context.Context, q execQuerier, chatID string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE chat_id = ?`, chatID).Scan(&n)
	return n, err
}

// oneToOneTarget returns the one-to-one chat for a Facebook user id, creating
// fb:live:<id> when there is none so the roster rows have somewhere to go.
func oneToOneTarget(ctx context.Context, q execQuerier, key int64, from string) (string, error) {
	var id string
	err := q.QueryRowContext(ctx, `
		SELECT id FROM chats WHERE fb_thread_key = ? AND id != ?
		ORDER BY (kind = 'individual') DESC, encrypted DESC, id ASC LIMIT 1`, key, from).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	id = fmt.Sprintf("fb:live:%d", key)
	var name string
	if err = q.QueryRowContext(ctx, `SELECT name FROM contacts WHERE id = ?`, fmt.Sprintf("fbp:%d", key)).Scan(&name); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if name == "" {
		name = strconv.FormatInt(key, 10)
	}
	if _, err = q.ExecContext(ctx, `
		INSERT INTO chats (id, fb_thread_key, kind, name) VALUES (?, ?, 'individual', ?)
		ON CONFLICT(id) DO UPDATE SET fb_thread_key = CASE WHEN fb_thread_key = 0 THEN excluded.fb_thread_key ELSE fb_thread_key END`,
		id, key, name); err != nil {
		return "", err
	}
	return id, nil
}

// mergeChat moves everything stored under from onto to and deletes from.
// dropRoster skips copying group_members, for a one-to-one chat that was
// mistaken for a group.
func mergeChat(ctx context.Context, tx execQuerier, from, to string, dropRoster bool) error {
	if from == "" || to == "" || from == to {
		return nil
	}
	var fromKey int64
	var fromJID, fromName string
	var fromActivity, fromRead int64
	var fromEncrypted bool
	if err := tx.QueryRowContext(ctx, `
		SELECT fb_thread_key, live_jid, name, last_activity, last_read, encrypted FROM chats WHERE id = ?`, from).
		Scan(&fromKey, &fromJID, &fromName, &fromActivity, &fromRead, &fromEncrypted); err != nil {
		return fmt.Errorf("chat %s: %w", from, err)
	}
	stmts := []string{
		`UPDATE OR IGNORE messages SET chat_id = ?2 WHERE chat_id = ?1`,
		`DELETE FROM messages WHERE chat_id = ?1`,
		`UPDATE OR IGNORE reactions SET chat_id = ?2 WHERE chat_id = ?1`,
		`DELETE FROM reactions WHERE chat_id = ?1`,
		`UPDATE OR IGNORE attachments SET chat_id = ?2 WHERE chat_id = ?1`,
		`DELETE FROM attachments WHERE chat_id = ?1`,
		`UPDATE OR IGNORE message_media_text SET chat_id = ?2 WHERE chat_id = ?1 AND EXISTS (
			SELECT 1 FROM messages m WHERE m.chat_id = ?2 AND m.id = message_media_text.message_id AND m.kind != 'unsent')`,
		`DELETE FROM message_media_text WHERE chat_id = ?1`,
		`UPDATE OR IGNORE message_embeddings SET chat_id = ?2 WHERE chat_id = ?1`,
		`DELETE FROM message_embeddings WHERE chat_id = ?1`,
		`UPDATE OR IGNORE media_visual_index SET chat_id = ?2 WHERE chat_id = ?1`,
		`DELETE FROM media_visual_index WHERE chat_id = ?1`,
		`INSERT OR IGNORE INTO chat_participants (chat_id, contact_id) SELECT ?2, contact_id FROM chat_participants WHERE chat_id = ?1`,
		`DELETE FROM chat_participants WHERE chat_id = ?1`,
		`INSERT OR IGNORE INTO chat_labels (chat_id, label) SELECT ?2, label FROM chat_labels WHERE chat_id = ?1`,
		`DELETE FROM chat_labels WHERE chat_id = ?1`,
		`UPDATE contact_facts SET source_chat_id = ?2 WHERE source_chat_id = ?1`,
		`UPDATE contact_fact_proposals SET source_chat_id = ?2 WHERE source_chat_id = ?1`,
	}
	if !dropRoster {
		stmts = append(stmts,
			`INSERT OR IGNORE INTO group_members (chat_id, contact_id, admin, updated_ms) SELECT ?2, contact_id, admin, updated_ms FROM group_members WHERE chat_id = ?1`)
	}
	stmts = append(stmts, `DELETE FROM group_members WHERE chat_id = ?1`)
	// Workflow tables are additive migrations, so migration 16 can run before
	// they exist. Move them when present: a confirmed archive/live merge should
	// carry pending media work and drafts, not lose them with the removed id.
	if ok, err := hasTableCtx(ctx, tx, "media_downloads"); err != nil {
		return err
	} else if ok {
		stmts = append(stmts,
			`UPDATE OR IGNORE media_downloads SET chat_id = ?2 WHERE chat_id = ?1`,
			`DELETE FROM media_downloads WHERE chat_id = ?1`)
	}
	if ok, err := hasTableCtx(ctx, tx, "reply_drafts"); err != nil {
		return err
	} else if ok {
		stmts = append(stmts, `UPDATE reply_drafts SET chat_id = ?2 WHERE chat_id = ?1`)
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q, from, to); err != nil {
			return fmt.Errorf("merge chat %s into %s: %w", from, to, err)
		}
	}
	// The links move last: the unique indexes allow one owner per key.
	if _, err := tx.ExecContext(ctx, `DELETE FROM chats WHERE id = ?`, from); err != nil {
		return err
	}
	jid := fromJID
	if dropRoster {
		// A one-to-one chat has no group JID; the fake one is not kept.
		jid = ""
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE chats SET
			fb_thread_key = CASE WHEN fb_thread_key = 0 THEN ?2 ELSE fb_thread_key END,
			live_jid      = CASE WHEN live_jid = '' THEN ?3 ELSE live_jid END,
			last_activity = MAX(last_activity, ?4),
			last_read     = MAX(last_read, ?5),
			encrypted     = MAX(encrypted, ?6)
		WHERE id = ?1`, to, fromKey, jid, fromActivity, fromRead, fromEncrypted); err != nil {
		return err
	}
	if !dropRoster && fromName != "" && !PlaceholderGroupTitle(fromName, JIDUser(fromJID)) {
		var toName string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM chats WHERE id = ?`, to).Scan(&toName); err != nil {
			return err
		}
		generated, err := storedGroupTitleGenerated(ctx, tx, to, toName, JIDUser(fromJID))
		if err != nil {
			return err
		}
		if toName == "" || generated {
			if _, err := tx.ExecContext(ctx, `UPDATE chats SET name = ? WHERE id = ?`, fromName, to); err != nil {
				return err
			}
		}
	}
	return nil
}
