package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Identity links. The Facebook export names a person by a slug of their
// display name (p:jane-doe). The live client names the same person by their
// numeric Facebook id (fbp:1000...). When the owner confirms that an archive
// one-to-one chat is the live thread with that key, the archive person in that
// chat and the live id are the same human. LinkIdentities folds the archive id
// into the live id and keeps the old id as an alias, so a lookup by either id
// lands on one record.
//
// The merge moves every row that names the old id: messages, reactions,
// participants, group members, tags, notes, tag proposals, facts and fact
// proposals. When both ids hold the same row, the live id's row is kept and the
// duplicate is dropped. Notes are joined, never dropped. The merge is
// idempotent: a second run finds nothing left to move.

// ContactAlias is one old contact id that now points at another contact.
type ContactAlias struct {
	AliasID   string
	ContactID string
	Source    string
	CreatedAt int64
}

func addIdentityTables(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS contact_aliases (
			alias_id   TEXT PRIMARY KEY,
			contact_id TEXT NOT NULL,
			source     TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL DEFAULT 0,
			CHECK (alias_id != contact_id)
		);
		CREATE INDEX IF NOT EXISTS contact_aliases_contact ON contact_aliases(contact_id);
	`)
	return err
}

// loadAliases reads the alias table into memory. Writes consult it on every
// insert, so it has to be cheap.
func (s *Store) loadAliases(ctx context.Context) error {
	ok, err := hasTableCtx(ctx, s.db, "contact_aliases")
	if err != nil || !ok {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT alias_id, contact_id FROM contact_aliases`)
	if err != nil {
		return err
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var alias, canonical string
		if err = rows.Scan(&alias, &canonical); err != nil {
			return err
		}
		m[alias] = canonical
	}
	if err = rows.Err(); err != nil {
		return err
	}
	s.aliasMu.Lock()
	s.aliases = m
	s.aliasMu.Unlock()
	return nil
}

func hasTableCtx(ctx context.Context, db interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, name string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}

// RefreshAliases picks up identity merges committed by another process, such
// as the terminal link-chat command while an MCP server is already running.
func (s *Store) RefreshAliases(ctx context.Context) error {
	return s.loadAliases(ctx)
}

// CanonicalContactID returns the contact id that id was merged into, or id
// itself. Chains are followed a bounded number of steps.
func (s *Store) CanonicalContactID(id string) string {
	id = strings.TrimSpace(id)
	if s == nil || id == "" {
		return id
	}
	s.aliasMu.RLock()
	defer s.aliasMu.RUnlock()
	for i := 0; i < 8; i++ {
		next, ok := s.aliases[id]
		if !ok || next == "" || next == id {
			return id
		}
		id = next
	}
	return id
}

// ContactAliases lists the old ids folded into contactID.
func (s *Store) ContactAliases(ctx context.Context, contactID string) ([]string, error) {
	contactID = s.CanonicalContactID(contactID)
	rows, err := s.db.QueryContext(ctx, `SELECT alias_id FROM contact_aliases WHERE contact_id = ? ORDER BY alias_id`, contactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// IdentityLink is one archive id that was folded into a live id.
type IdentityLink struct {
	From string
	To   string
}

// LinkIdentities finds archive people whose one-to-one chat has a confirmed
// live Facebook link and merges them into that id. It returns the merges made.
func (s *Store) LinkIdentities(ctx context.Context) ([]IdentityLink, error) {
	// Merges move messages and senders under the cached vectors.
	defer s.dropVectorCache()
	defer s.dropVisualCache()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	links, err := linkIdentities(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if len(links) > 0 {
		if err = s.loadAliases(ctx); err != nil {
			return links, err
		}
	}
	return links, nil
}

type execQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ownContactIDs are the ids the account owner wrote under. They are never
// merged into someone else.
func ownContactIDs(ctx context.Context, q execQuerier) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT sender_id FROM messages WHERE from_me = 1 AND sender_id != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func linkIdentities(ctx context.Context, tx execQuerier) ([]IdentityLink, error) {
	own, err := ownContactIDs(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, fb_thread_key FROM chats
		WHERE kind = 'individual' AND fb_thread_key > 0 AND link_confirmed = 1
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	type linked struct {
		chat string
		key  int64
	}
	var chats []linked
	for rows.Next() {
		var c linked
		if err = rows.Scan(&c.chat, &c.key); err != nil {
			rows.Close()
			return nil, err
		}
		chats = append(chats, c)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// candidate archive id -> live ids it could be. An archive id seen in two
	// linked chats with different live ids is two people sharing a name and
	// is left alone.
	targets := map[string]map[string]bool{}
	conflicted := map[string]bool{}
	for _, c := range chats {
		live := "fbp:" + strconv.FormatInt(c.key, 10)
		peers, err := identityPeersInChat(ctx, tx, c.chat, own)
		if err != nil {
			return nil, err
		}
		var archive []string
		numeric := chatNumericID(c.chat, 0)
		conflict := own[live] || (numeric != "" && "fbp:"+numeric != live)
		for _, id := range peers {
			switch {
			case strings.HasPrefix(id, "p:"):
				archive = append(archive, id)
			case strings.HasPrefix(id, "fbp:") && id != live:
				conflict = true
			}
		}
		// A merge rewrites every occurrence of the slug. Evidence in
		// another chat cannot override a contradictory participant here.
		if conflict || len(archive) != 1 {
			for _, id := range archive {
				conflicted[id] = true
			}
			continue
		}
		from := archive[0]
		if targets[from] == nil {
			targets[from] = map[string]bool{}
		}
		targets[from][live] = true
	}
	var out []IdentityLink
	for from, set := range targets {
		if conflicted[from] || len(set) != 1 {
			continue
		}
		archiveChats, countErr := archiveIdentityChatCount(ctx, tx, from)
		if countErr != nil {
			return nil, countErr
		}
		if archiveChats != 1 {
			continue
		}
		var to string
		for id := range set {
			to = id
		}
		if err = mergeContact(ctx, tx, from, to, "archive_thread_link"); err != nil {
			return nil, fmt.Errorf("merge %s into %s: %w", from, to, err)
		}
		out = append(out, IdentityLink{From: from, To: to})
	}
	return out, nil
}

// archiveIdentityChatCount counts separate imported one-to-one conversations
// that mention an export-style person. More than one means the export itself
// cannot tell whether they are the same person or two namesakes, so no
// irreversible identity merge is safe even when only one thread is linked.
func archiveIdentityChatCount(ctx context.Context, q execQuerier, contactID string) (int, error) {
	var count int
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT c.id)
		FROM chats c
		WHERE c.kind = 'individual' AND c.id NOT LIKE 'fb:live:%'
			AND (EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = c.id AND cp.contact_id = ?)
				OR EXISTS (SELECT 1 FROM messages m WHERE m.chat_id = c.id AND m.sender_id = ? AND m.from_me = 0))`,
		contactID, contactID).Scan(&count)
	return count, err
}

// identityPeersInChat returns the archive and live ids of everyone in a
// chat other than the owner. Participants and senders both count.
func identityPeersInChat(ctx context.Context, q execQuerier, chatID string, own map[string]bool) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT contact_id FROM chat_participants WHERE chat_id = ?
		UNION
		SELECT DISTINCT sender_id FROM messages WHERE chat_id = ? AND from_me = 0`, chatID, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		if id == "" || own[id] {
			continue
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// mergeContact folds from into to inside the caller's transaction.
func mergeContact(ctx context.Context, tx execQuerier, from, to, source string) error {
	if from == "" || to == "" || from == to {
		return nil
	}
	var fromName, toName string
	fromErr := tx.QueryRowContext(ctx, `SELECT name FROM contacts WHERE id = ?`, from).Scan(&fromName)
	if fromErr != nil && !errors.Is(fromErr, sql.ErrNoRows) {
		return fromErr
	}
	toErr := tx.QueryRowContext(ctx, `SELECT name FROM contacts WHERE id = ?`, to).Scan(&toName)
	if toErr != nil && !errors.Is(toErr, sql.ErrNoRows) {
		return toErr
	}
	switch {
	case errors.Is(toErr, sql.ErrNoRows):
		name := fromName
		if name == "" {
			name = strings.TrimPrefix(to, "fbp:")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO contacts (id, name) VALUES (?, ?)`, to, name); err != nil {
			return err
		}
	case fromName != "" && preferDisplayName(contactNumericID(to), toName, fromName):
		if _, err := tx.ExecContext(ctx, `UPDATE contacts SET name = ? WHERE id = ?`, fromName, to); err != nil {
			return err
		}
	}
	stmts := []string{
		`UPDATE messages SET sender_id = ?2 WHERE sender_id = ?1`,
		`UPDATE OR IGNORE reactions SET sender_id = ?2 WHERE sender_id = ?1`,
		`DELETE FROM reactions WHERE sender_id = ?1`,
		`INSERT OR IGNORE INTO chat_participants (chat_id, contact_id) SELECT chat_id, ?2 FROM chat_participants WHERE contact_id = ?1`,
		`DELETE FROM chat_participants WHERE contact_id = ?1`,
		`INSERT OR IGNORE INTO group_members (chat_id, contact_id, admin, updated_ms) SELECT chat_id, ?2, admin, updated_ms FROM group_members WHERE contact_id = ?1`,
		`DELETE FROM group_members WHERE contact_id = ?1`,
		`INSERT OR IGNORE INTO contact_tags (contact_id, tag, source, created_at) SELECT ?2, tag, source, created_at FROM contact_tags WHERE contact_id = ?1`,
		`DELETE FROM contact_tags WHERE contact_id = ?1`,
		`UPDATE OR IGNORE contact_tag_suggestions SET contact_id = ?2 WHERE contact_id = ?1`,
		`DELETE FROM contact_tag_suggestions WHERE contact_id = ?1`,
		`UPDATE OR IGNORE contact_facts SET contact_id = ?2 WHERE contact_id = ?1`,
		// What is left is an open fact with the same kind and text as one the
		// live id already holds. Keep it, closed, so nothing is lost.
		`UPDATE contact_facts SET contact_id = ?2, status = 'resolved', resolved_at = MAX(updated_at, 1) WHERE contact_id = ?1`,
		`UPDATE OR IGNORE contact_fact_proposals SET contact_id = ?2 WHERE contact_id = ?1`,
		`DELETE FROM contact_fact_proposals WHERE contact_id = ?1`,
		`UPDATE contact_aliases SET contact_id = ?2 WHERE contact_id = ?1`,
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q, from, to); err != nil {
			return fmt.Errorf("%s: %w", strings.Fields(q)[0], err)
		}
	}
	if err := mergeNotes(ctx, tx, from, to); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM contacts WHERE id = ?`, from); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO contact_aliases (alias_id, contact_id, source, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(alias_id) DO UPDATE SET contact_id = excluded.contact_id`,
		from, to, source, time.Now().UnixMilli())
	return err
}

func mergeNotes(ctx context.Context, tx execQuerier, from, to string) error {
	var fromNote string
	var fromAt int64
	err := tx.QueryRowContext(ctx, `SELECT note, updated_at FROM contact_notes WHERE contact_id = ?`, from).Scan(&fromNote, &fromAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var toNote string
	var toAt int64
	err = tx.QueryRowContext(ctx, `SELECT note, updated_at FROM contact_notes WHERE contact_id = ?`, to).Scan(&toNote, &toAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err = tx.ExecContext(ctx, `INSERT INTO contact_notes (contact_id, note, updated_at) VALUES (?, ?, ?)`, to, fromNote, fromAt); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		joined := toNote
		if strings.TrimSpace(fromNote) != strings.TrimSpace(toNote) {
			joined = toNote + "\n\n" + fromNote
		}
		if _, err = tx.ExecContext(ctx, `UPDATE contact_notes SET note = ?, updated_at = ? WHERE contact_id = ?`, joined, max(fromAt, toAt), to); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM contact_notes WHERE contact_id = ?`, from)
	return err
}

func (s *Store) canonicalMembers(in []Contact) []Contact {
	out := make([]Contact, len(in))
	for i, m := range in {
		m.ID = s.CanonicalContactID(m.ID)
		out[i] = m
	}
	return out
}
