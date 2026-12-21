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

var (
	// ErrAmbiguous is wrapped when a group name matches more than one chat.
	ErrAmbiguous = errors.New("store: ambiguous")
	// ErrNotGroup is wrapped when a chat id belongs to a one-to-one chat.
	ErrNotGroup = errors.New("store: not a group")
)

// AmbiguousGroupError is returned by FindGroup when more than one group matches.
type AmbiguousGroupError struct {
	Query string
	N     int
}

func (e *AmbiguousGroupError) Error() string {
	return fmt.Sprintf("%d groups match %q", e.N, e.Query)
}

func (e *AmbiguousGroupError) Is(target error) bool {
	return target == ErrAmbiguous
}

// JIDUser returns the local part of a JID, before '@'.
func JIDUser(jid string) string {
	if i := strings.IndexByte(jid, '@'); i > 0 {
		return jid[:i]
	}
	return ""
}

// groupTitleUser is the id a generated "Group <id>" title carries: the user
// part of the group's live JID, or its thread key when the group was created
// from the inbox before its JID was known.
func groupTitleUser(liveJID string, threadKey int64) string {
	if user := JIDUser(liveJID); user != "" {
		return user
	}
	if threadKey != 0 {
		return strconv.FormatInt(threadKey, 10)
	}
	return ""
}

// PlaceholderGroupTitle reports whether name looks generated because the group
// had no real title. "Group: Ana", "Group 999", "username" and a blank are
// placeholders. A title that merely starts with the word Group is not. It is a
// shape check for incoming names. A stored title is judged by
// generatedGroupTitle, which also checks the roster.
func PlaceholderGroupTitle(name, jidUser string) bool {
	name = strings.TrimSpace(name)
	if PlaceholderDisplayName(name, jidUser) || strings.EqualFold(name, "group") {
		return true
	}
	if strings.HasPrefix(strings.ToLower(name), "group:") {
		return true
	}
	return jidUser != "" && name == "Group "+jidUser
}

// generatedGroupTitle reports whether a stored group title was made up here
// rather than set on Messenger: a placeholder, "Group <jid>", or "Group: "
// followed only by names (or ids) of people stored in that chat. A real title
// such as "Group: Weekend" names nobody in the roster, so it is never replaced.
func generatedGroupTitle(name, jidUser string, members []Contact) bool {
	name = strings.TrimSpace(name)
	if PlaceholderDisplayName(name, jidUser) || strings.EqualFold(name, "group") || (jidUser != "" && name == "Group "+jidUser) {
		return true
	}
	rest, ok := strings.CutPrefix(name, "Group: ")
	if !ok || len(members) == 0 {
		return false
	}
	known := make(map[string]bool, 2*len(members))
	for _, member := range members {
		if n := strings.TrimSpace(member.Name); n != "" {
			known[Fold(n)] = true
		}
		if user := strings.TrimPrefix(member.ID, "fbp:"); user != "" {
			known[Fold(user)] = true
		}
	}
	for _, part := range strings.Split(rest, ", ") {
		if part = strings.TrimSpace(part); part == "" || !known[Fold(part)] {
			return false
		}
	}
	return true
}

// storedGroupTitleGenerated applies generatedGroupTitle to a stored chat,
// with its roster and its known participants as the names to match.
func storedGroupTitleGenerated(ctx context.Context, q queryer, chatID, name, jidUser string) (bool, error) {
	if !PlaceholderGroupTitle(name, jidUser) {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT gm.contact_id, COALESCE(ct.name, '')
		FROM group_members gm LEFT JOIN contacts ct ON ct.id = gm.contact_id
		WHERE gm.chat_id = ?1
		UNION
		SELECT cp.contact_id, COALESCE(ct.name, '')
		FROM chat_participants cp LEFT JOIN contacts ct ON ct.id = cp.contact_id
		WHERE cp.chat_id = ?1`, chatID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var members []Contact
	for rows.Next() {
		var c Contact
		if err = rows.Scan(&c.ID, &c.Name); err != nil {
			return false, err
		}
		members = append(members, c)
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	return generatedGroupTitle(name, jidUser, members), nil
}

// GeneratedGroupTitle reports whether a group's stored title was generated
// (see generatedGroupTitle) and may be rebuilt.
func (s *Store) GeneratedGroupTitle(ctx context.Context, chat *Chat) (bool, error) {
	if chat == nil || chat.Kind != "group" {
		return false, nil
	}
	return storedGroupTitleGenerated(ctx, s.db, chat.ID, chat.Name, groupTitleUser(chat.LiveJID, chat.FBThreadKey))
}

// ImproveGroupName stores a group title and reports whether the row changed.
// A real title replaces a generated one such as "Group: Sam Rivers", and a
// rename replaces the previous real title. A placeholder never replaces a
// real title.
func (s *Store) ImproveGroupName(ctx context.Context, chatID, name string) (bool, error) {
	name = strings.TrimSpace(name)
	if chatID == "" || name == "" || strings.EqualFold(name, "username") {
		return false, nil
	}
	chat, err := s.Chat(ctx, chatID)
	if err != nil {
		return false, err
	}
	if chat.Kind != "group" || name == chat.Name {
		return false, nil
	}
	user := groupTitleUser(chat.LiveJID, chat.FBThreadKey)
	if PlaceholderGroupTitle(name, user) && strings.TrimSpace(chat.Name) != "" {
		generated, err := s.GeneratedGroupTitle(ctx, chat)
		if err != nil {
			return false, err
		}
		if !generated {
			return false, nil
		}
	}
	// Compare-and-swap: a title stored after the read above is kept.
	res, err := s.db.ExecContext(ctx, `UPDATE chats SET name = ? WHERE id = ? AND name = ?`, name, chatID, chat.Name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ReplaceGroupMembers replaces the stored roster of a group. An empty list
// leaves the current roster in place, so a failed fetch cannot wipe it.
func (s *Store) ReplaceGroupMembers(ctx context.Context, chatID string, members []Contact) error {
	members = dedupeMembers(s.canonicalMembers(members))
	if chatID == "" || len(members) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM group_members WHERE chat_id = ?`, chatID); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO group_members (chat_id, contact_id, admin, updated_ms) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().UnixMilli()
	for _, member := range members {
		admin := 0
		if member.Admin {
			admin = 1
		}
		if _, err = stmt.ExecContext(ctx, chatID, member.ID, admin, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ChatHasContact reports whether the person is visible in the chat as a
// participant, group member, non-owner sender or reactor. Aliases merged into
// the same person count as the same evidence.
func (s *Store) ChatHasContact(ctx context.Context, chatID, contactID string) (bool, error) {
	for _, id := range s.contactIDsFor(contactID) {
		var one int
		err := s.db.QueryRowContext(ctx, `
			SELECT 1 WHERE
				EXISTS (SELECT 1 FROM chat_participants WHERE chat_id = ? AND contact_id = ?)
				OR EXISTS (SELECT 1 FROM group_members WHERE chat_id = ? AND contact_id = ?)
				OR EXISTS (SELECT 1 FROM messages WHERE chat_id = ? AND sender_id = ? AND from_me = 0)
				OR EXISTS (SELECT 1 FROM reactions WHERE chat_id = ? AND sender_id = ?)`,
			chatID, id, chatID, id, chatID, id, chatID, id).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	return false, nil
}

// UpsertGroupMember inserts or refreshes one roster entry. A later call that
// does not mark the person as admin leaves an existing admin flag set.
func (s *Store) UpsertGroupMember(ctx context.Context, chatID string, member Contact) error {
	member.ID = s.CanonicalContactID(member.ID)
	if chatID == "" || member.ID == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	admin := 0
	if member.Admin {
		admin = 1
	}
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO group_members (chat_id, contact_id, admin, updated_ms) VALUES (?, ?, ?, ?)
		ON CONFLICT(chat_id, contact_id) DO UPDATE SET
			admin = MAX(group_members.admin, excluded.admin),
			updated_ms = excluded.updated_ms`,
		chatID, member.ID, admin, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO chat_participants (chat_id, contact_id) VALUES (?, ?)`, chatID, member.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// SetGroupMemberAdmin sets the admin flag, inserting the member when missing.
func (s *Store) SetGroupMemberAdmin(ctx context.Context, chatID, contactID string, admin bool) error {
	contactID = s.CanonicalContactID(contactID)
	if chatID == "" || contactID == "" {
		return nil
	}
	flag := 0
	if admin {
		flag = 1
	}
	now := time.Now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO group_members (chat_id, contact_id, admin, updated_ms) VALUES (?, ?, ?, ?)
		ON CONFLICT(chat_id, contact_id) DO UPDATE SET
			admin = excluded.admin,
			updated_ms = excluded.updated_ms`,
		chatID, contactID, flag, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO chat_participants (chat_id, contact_id) VALUES (?, ?)`, chatID, contactID); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveGroupMember drops one person from the roster and from the participant links.
func (s *Store) RemoveGroupMember(ctx context.Context, chatID, contactID string) error {
	contactID = s.CanonicalContactID(contactID)
	if chatID == "" || contactID == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM group_members WHERE chat_id = ? AND contact_id = ?`, chatID, contactID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM chat_participants WHERE chat_id = ? AND contact_id = ?`, chatID, contactID); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearGroupMembers drops the whole roster and the participant links for a chat.
func (s *Store) ClearGroupMembers(ctx context.Context, chatID string) error {
	if chatID == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM group_members WHERE chat_id = ?`, chatID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM chat_participants WHERE chat_id = ?`, chatID); err != nil {
		return err
	}
	return tx.Commit()
}

// GroupMembers returns the stored roster, ordered by display name.
// The list is empty when no roster has been stored.
func (s *Store) GroupMembers(ctx context.Context, chatID string) ([]Contact, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT gm.contact_id, COALESCE(ct.name, ''), gm.admin
		FROM group_members gm
		LEFT JOIN contacts ct ON ct.id = gm.contact_id
		WHERE gm.chat_id = ?
		ORDER BY ct.name COLLATE NOCASE, gm.contact_id`, chatID)
	if err != nil {
		return nil, err
	}
	return scanMembers(rows)
}

// SeenGroupSenders returns distinct senders of messages in the chat.
// This is not a membership list. People who never wrote are absent, and
// people who left can still appear.
func (s *Store) SeenGroupSenders(ctx context.Context, chatID string) ([]Contact, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.sender_id, COALESCE(ct.name, ''), 0
		FROM messages m
		LEFT JOIN contacts ct ON ct.id = m.sender_id
		WHERE m.chat_id = ? AND m.sender_id != ''
		GROUP BY m.sender_id
		ORDER BY ct.name COLLATE NOCASE, m.sender_id`, chatID)
	if err != nil {
		return nil, err
	}
	return scanMembers(rows)
}

func scanMembers(rows *sql.Rows) ([]Contact, error) {
	defer rows.Close()
	var out []Contact
	for rows.Next() {
		var (
			member Contact
			admin  int
		)
		if err := rows.Scan(&member.ID, &member.Name, &admin); err != nil {
			return nil, err
		}
		member.Kind = "contact"
		member.Admin = admin != 0
		out = append(out, member)
	}
	return out, rows.Err()
}

// FindGroup resolves a group by chat id, live JID, or name.
func (s *Store) FindGroup(ctx context.Context, query string) (*Chat, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, ErrEmptyQuery
	}
	if chat, err := s.Chat(ctx, query); err == nil {
		if chat.Kind != "group" {
			return nil, fmt.Errorf("chat %q: %w", query, ErrNotGroup)
		}
		return chat, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if chat, err := s.ChatByLiveJID(ctx, query); err == nil {
		if chat.Kind != "group" {
			return nil, fmt.Errorf("chat %q: %w", query, ErrNotGroup)
		}
		return chat, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if strings.HasSuffix(query, "@g.us") {
		if chat, err := s.Chat(ctx, "fb:live:group:"+query); err == nil {
			if chat.Kind != "group" {
				return nil, fmt.Errorf("chat %q: %w", query, ErrNotGroup)
			}
			return chat, nil
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}

	rows, err := s.db.QueryContext(ctx, chatSelect+` WHERE c.kind = 'group'`)
	if err != nil {
		return nil, err
	}
	groups, err := scanChats(rows)
	if err != nil {
		return nil, err
	}
	needle := Fold(query)
	var exact, partial []Chat
	for _, group := range groups {
		folded := Fold(group.Name)
		if folded == needle || stripGroupLabel(folded) == needle {
			exact = append(exact, group)
			continue
		}
		if needle != "" && strings.Contains(folded, needle) {
			partial = append(partial, group)
		}
	}
	switch {
	case len(exact) == 1:
		chat := exact[0]
		return &chat, nil
	case len(exact) > 1:
		return nil, &AmbiguousGroupError{Query: query, N: len(exact)}
	case len(partial) == 1:
		chat := partial[0]
		return &chat, nil
	case len(partial) > 1:
		return nil, &AmbiguousGroupError{Query: query, N: len(partial)}
	default:
		return nil, fmt.Errorf("group %q: %w", query, ErrNotFound)
	}
}

func stripGroupLabel(folded string) string {
	const prefix = "group:"
	if !strings.HasPrefix(folded, prefix) {
		return ""
	}
	return strings.TrimSpace(folded[len(prefix):])
}

func dedupeMembers(members []Contact) []Contact {
	index := make(map[string]int, len(members))
	out := make([]Contact, 0, len(members))
	for _, member := range members {
		if member.ID == "" {
			continue
		}
		if i, ok := index[member.ID]; ok {
			if member.Admin {
				out[i].Admin = true
			}
			if strings.TrimSpace(out[i].Name) == "" {
				out[i].Name = member.Name
			}
			continue
		}
		index[member.ID] = len(out)
		out = append(out, member)
	}
	return out
}

// PlaceholderLiveGroups returns live groups whose title was generated
// (see generatedGroupTitle), newest first.
func (s *Store) PlaceholderLiveGroups(ctx context.Context) ([]Chat, error) {
	rows, err := s.db.QueryContext(ctx, chatSelect+` WHERE c.kind = 'group' AND c.live_jid != '' ORDER BY c.last_activity DESC`)
	if err != nil {
		return nil, err
	}
	chats, err := scanChats(rows)
	if err != nil {
		return nil, err
	}
	out := chats[:0]
	for _, chat := range chats {
		generated, err := s.GeneratedGroupTitle(ctx, &chat)
		if err != nil {
			return nil, err
		}
		if generated {
			out = append(out, chat)
		}
	}
	return out, nil
}
