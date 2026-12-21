// Package store keeps chats, contacts and messages in SQLite. Search uses an
// FTS5 trigram index when the driver was built with FTS5, and a scan over a
// folded copy of the text otherwise.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

// Limits for the list and search calls. A zero or negative limit is read as
// defaultLimit, and nothing returns more than maxLimit rows.
const (
	defaultLimit = 50
	maxLimit     = 500
)

type Store struct {
	db       *dbRouter
	fts      bool
	classify intent.Classifier

	// aliases maps a merged-away contact id to the id it was folded into.
	// See identity.go.
	aliasMu sync.RWMutex
	aliases map[string]string

	// vecs caches decoded message vectors for semantic search.
	vecMu     sync.Mutex
	vecs      *vectorSet
	indexedAt indexState
	// pending is how many messages lacked a vector when the archive matched
	// pendingAt.
	pendingAt indexState
	pending   int

	// visualCache caches decoded int8 image vectors and perceptual hashes.
	visualMu    sync.Mutex
	visualCache *visualCacheSet
	visualGen   uint64

	// qvec caches the most recent query embeddings (LRU, capped at 32) so
	// pagination, person-boost, or repeated queries skip re-embedding.
	qvecMu    sync.Mutex
	qvecModel string
	qvecOrder []string
	qvecMap   map[string][]float32

	// hookEvents are the webhook events this process writes to the outbox;
	// hookWake tells the dispatcher a row was written. See webhook.go.
	hookMu     sync.RWMutex
	hookEvents map[string]bool
	hookWake   chan struct{}
}

type Chat struct {
	ID             string   `json:"chat_id"`
	FBThreadKey    int64    `json:"-"`
	LiveJID        string   `json:"-"`
	LinkConfirmed  bool     `json:"-"`
	Kind           string   `json:"kind"` // individual | group
	Encrypted      bool     `json:"encrypted"`
	Name           string   `json:"name"`
	LastActivity   int64    `json:"last_activity_ms"`
	LastRead       int64    `json:"-"`
	Snippet        string   `json:"snippet,omitempty"`
	UnreadMessages int      `json:"unread"` // received after LastRead
	Labels         []string `json:"labels,omitempty"`
	// LatestIntent is the intent of the newest message, including other.
	LatestIntent string `json:"latest_intent,omitempty"`
}

// Unread reports whether the user received messages after their last read point.
func (c Chat) Unread() bool { return c.UnreadMessages > 0 }

// HasLiveChatID reports the id shape allocated by the live synchronizer.
// Those ids are authoritative because they come from the thread key or JID.
// A link stored on any other id is an archive/imported association and needs
// explicit owner confirmation before it can be trusted.
func HasLiveChatID(id string) bool {
	return strings.HasPrefix(id, "fb:live:")
}

// compatibleLinkTransition reports whether a link edit only fills in missing
// identifiers for the same live endpoint. A group/thread JID whose user part
// is the thread key is the same endpoint; replacing or clearing an identifier
// is not. Compatible additions keep an owner confirmation valid, while every
// other edit on an imported chat revokes it.
func compatibleLinkTransition(oldKey int64, oldJID string, newKey int64, newJID string) bool {
	if oldKey == 0 && oldJID == "" {
		return false
	}
	if oldKey != 0 && oldKey != newKey {
		return false
	}
	if oldJID != "" && oldJID != newJID {
		return false
	}
	if newKey == 0 || newJID == "" {
		return true
	}
	jidKey, err := strconv.ParseInt(JIDUser(newJID), 10, 64)
	return err == nil && jidKey == newKey
}

func revokeChangedLinkConfirmation(ctx context.Context, tx *sql.Tx, chatID string, oldKey int64, oldJID string, newKey int64, newJID string) error {
	if HasLiveChatID(chatID) || compatibleLinkTransition(oldKey, oldJID, newKey, newJID) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE chats SET link_confirmed = 0 WHERE id = ?`, chatID)
	return err
}

type Message struct {
	ChatID   string `json:"chat_id"`
	ID       string `json:"id"`
	SenderID string `json:"sender_id"`
	FromMe   bool   `json:"from_me"`
	TS       int64  `json:"ts_ms"`
	Text     string `json:"text"`
	Kind     string `json:"kind"` // text | media | other
	EditedTS int64  `json:"edited_ts,omitempty"`
	Intent   string `json:"intent,omitempty"`
}

var (
	// ErrNotFound is wrapped by calls that name a chat that does not exist.
	ErrNotFound = errors.New("store: not found")
	// ErrEmptyQuery is returned when a search or contact lookup has no text.
	ErrEmptyQuery = errors.New("store: empty query")
	// ErrNoFTS5 is returned when the database already has an FTS index but this
	// binary cannot use FTS5. The index triggers would fail on every write, so
	// opening is refused instead of leaving a database that cannot be written.
	ErrNoFTS5 = errors.New("SQLite was built without FTS5 but this database has an FTS index: rebuild with `-tags sqlite_fts5`")
)

// LinkConflictError means a new chat tried to take a live thread key or JID
// that already belongs to another chat. OwnerID is that chat.
type LinkConflictError struct {
	Field   string
	Value   string
	OwnerID string
}

func (e *LinkConflictError) Error() string {
	if e == nil {
		return "store: live link already belongs to another chat"
	}
	return fmt.Sprintf("store: %s %s is already linked to chat %s", e.Field, e.Value, e.OwnerID)
}

func Open(path string) (*Store, error) {
	dsn, err := dataSourceName(path)
	if err != nil {
		return nil, err
	}
	if path != ":memory:" {
		if err = prepareDatabaseFile(path); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: writes are serialised, which is what a local archive wants,
	// and it keeps the WAL and the search fallback simple.
	db.SetMaxOpenConns(1)
	_, _ = db.Exec(`PRAGMA mmap_size = 268435456; PRAGMA cache_size = -32000; PRAGMA temp_store = MEMORY;`)
	if _, err = db.Exec(baseSchema + v2Schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	if err = migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	fts, err := initFTS(db)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err = finishMessageMigration(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("message migration: %w", err)
	}
	if err = initWorkflowSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if err = initWriteSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if err = initWebhookSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if err = initMediaTextSchema(db, fts); err != nil {
		db.Close()
		return nil, err
	}
	if err = initVisualIndexSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if path != ":memory:" {
		if err = secureJournalFiles(path); err != nil {
			db.Close()
			return nil, err
		}
	}
	router := &dbRouter{w: db}
	if path != ":memory:" {
		if router.r, err = openReader(path); err != nil {
			db.Close()
			return nil, err
		}
	}
	s := &Store{db: router, fts: fts, classify: intent.Rule(), hookWake: make(chan struct{}, 1)}
	if err = s.loadAliases(context.Background()); err != nil {
		router.Close()
		return nil, fmt.Errorf("load contact aliases: %w", err)
	}
	return s, nil
}

// SetClassifier replaces the keyword tagger. A model-based classifier can be
// installed here. Nil restores the keyword tagger. Labels outside the known
// set are stored as other.
func (s *Store) SetClassifier(c intent.Classifier) {
	if c == nil {
		c = intent.Rule()
	}
	s.classify = c
}

func (s *Store) messageIntent(text string) string {
	if s.classify == nil {
		return intent.Other
	}
	label := s.classify.Classify(text)
	if !intent.Valid(label) {
		return intent.Other
	}
	return label
}

// prepareDatabaseFile creates the file with owner-only permissions before
// SQLite touches it, and tightens an existing file. The archive holds private
// messages, so it must stay unreadable to other local users even when the
// database is not inside a private directory.
func prepareDatabaseFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("create database file: %w", err)
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("set database permissions: %w", err)
	}
	return nil
}

// secureJournalFiles tightens the WAL and shared-memory files SQLite creates
// next to the database. They do not exist on every open.
func secureJournalFiles(path string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("set permissions on %s%s: %w", path, suffix, err)
		}
	}
	return nil
}

// UsesFTS reports whether search can use the FTS5 trigram index. When it is
// false, Search still works, by scanning the folded text.
func (s *Store) UsesFTS() bool { return s.fts }

func dataSourceName(path string) (string, error) {
	if path == "" {
		return "", errors.New("store: empty database path")
	}
	if strings.ContainsAny(path, "?#") {
		return "", fmt.Errorf("store: database path %q must not contain '?' or '#'", path)
	}
	// immediate transactions take the write lock at BEGIN, so a second process
	// waits instead of failing when its read transaction cannot upgrade.
	// FULL keeps a committed transaction on disk across a power loss.
	return "file:" + path + "?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on&_txlock=immediate&_synchronous=FULL", nil
}

func (s *Store) Close() error { return s.db.Close() }

// UpsertChat keeps the newest activity and does not overwrite a known name or snippet with an empty one.
func (s *Store) UpsertChat(ctx context.Context, c Chat) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing, storedName, storedKind, storedJID string
	var storedKey int64
	err = tx.QueryRowContext(ctx, `SELECT id, name, kind, live_jid, fb_thread_key FROM chats WHERE id = ?`, c.ID).
		Scan(&existing, &storedName, &storedKind, &storedJID, &storedKey)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A placeholder never replaces a real name. The check runs inside this
	// immediate transaction, so a real name written meanwhile wins.
	if exists && placeholderChatName(c.Kind, c.Name, c.LiveJID, c.FBThreadKey, c.ID) {
		storedPlaceholder := placeholderChatName(storedKind, storedName, storedJID, storedKey, existing)
		if storedPlaceholder && storedKind == "group" && strings.TrimSpace(storedName) != "" {
			// "Group: Weekend" has the generated shape but is a real title.
			if storedPlaceholder, err = storedGroupTitleGenerated(ctx, tx, existing, storedName, groupTitleUser(storedJID, storedKey)); err != nil {
				return err
			}
		}
		if !storedPlaceholder {
			c.Name = ""
		}
	}
	if c.FBThreadKey != 0 {
		owner, found, err := otherChat(ctx, tx, `SELECT id FROM chats WHERE fb_thread_key = ? AND id != ?`, c.FBThreadKey, c.ID)
		if err != nil {
			return err
		}
		if found {
			if !exists {
				return &LinkConflictError{Field: "fb_thread_key", Value: strconv.FormatInt(c.FBThreadKey, 10), OwnerID: owner}
			}
			c.FBThreadKey = 0
		}
	}
	if c.LiveJID != "" {
		owner, found, err := otherChat(ctx, tx, `SELECT id FROM chats WHERE live_jid = ? AND id != ?`, c.LiveJID, c.ID)
		if err != nil {
			return err
		}
		if found {
			if !exists {
				return &LinkConflictError{Field: "live_jid", Value: c.LiveJID, OwnerID: owner}
			}
			c.LiveJID = ""
		}
	}
	finalKey := storedKey
	if c.FBThreadKey != 0 {
		finalKey = c.FBThreadKey
	}
	finalJID := storedJID
	if c.LiveJID != "" {
		finalJID = c.LiveJID
	}
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO chats (id, fb_thread_key, live_jid, kind, encrypted, name, last_activity, last_read, snippet)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			fb_thread_key = CASE WHEN excluded.fb_thread_key != 0 THEN excluded.fb_thread_key ELSE fb_thread_key END,
			live_jid      = CASE WHEN excluded.live_jid != '' THEN excluded.live_jid ELSE live_jid END,
			kind          = excluded.kind,
			encrypted     = MAX(encrypted, excluded.encrypted),
			name          = CASE WHEN excluded.name != '' THEN excluded.name ELSE name END,
			last_activity = MAX(last_activity, excluded.last_activity),
			last_read     = MAX(last_read, excluded.last_read),
			snippet       = CASE WHEN excluded.snippet != '' AND excluded.last_activity >= last_activity THEN excluded.snippet ELSE snippet END`,
		c.ID, c.FBThreadKey, c.LiveJID, c.Kind, c.Encrypted, c.Name, c.LastActivity, c.LastRead, c.Snippet); err != nil {
		return err
	}
	if exists {
		if err = revokeChangedLinkConfirmation(ctx, tx, c.ID, storedKey, storedJID, finalKey, finalJID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func otherChat(ctx context.Context, tx *sql.Tx, query string, key any, id string) (owner string, found bool, err error) {
	err = tx.QueryRowContext(ctx, query, key, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return owner, true, nil
}

// MarkRead records that the chat was read up to ts. It never moves last_read
// backwards, so a late read receipt for an old message cannot hide new activity.
func (s *Store) MarkRead(ctx context.Context, chatID string, ts int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE chats SET last_read = MAX(last_read, ?) WHERE id = ?`, ts, chatID)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed > 0 {
		return nil
	}
	// SQLite reports zero changed rows both for a missing chat and for an update
	// that left last_read alone, so the row has to be looked up.
	var exists int
	err = s.db.QueryRowContext(ctx, `SELECT 1 FROM chats WHERE id = ?`, chatID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("chat %q: %w", chatID, ErrNotFound)
	}
	return err
}

func (s *Store) UpsertContact(ctx context.Context, id, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "username") {
		return nil
	}
	id = s.CanonicalContactID(id)
	numeric := contactNumericID(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old string
	err = tx.QueryRowContext(ctx, `SELECT name FROM contacts WHERE id = ?`, id).Scan(&old)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err = tx.ExecContext(ctx, `INSERT INTO contacts (id, name) VALUES (?, ?)`, id, name); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if !preferDisplayName(numeric, old, name) {
			return nil
		}
		if _, err = tx.ExecContext(ctx, `UPDATE contacts SET name = ? WHERE id = ?`, name, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ImproveChatName stores name when it is a better display name than the one
// already on the chat. A real name replaces the "username" placeholder, "Unknown",
// or the numeric Facebook id. A placeholder never replaces a real name.
func (s *Store) ImproveChatName(ctx context.Context, chatID, name string) error {
	name = strings.TrimSpace(name)
	if chatID == "" || name == "" || strings.EqualFold(name, "username") {
		return nil
	}
	chat, err := s.Chat(ctx, chatID)
	if err != nil {
		return err
	}
	if !preferDisplayName(chatNumericID(chat.ID, chat.FBThreadKey), chat.Name, name) {
		return nil
	}
	// Compare-and-swap: a name stored after the read above is kept.
	_, err = s.db.ExecContext(ctx, `UPDATE chats SET name = ? WHERE id = ? AND name = ?`, name, chatID, chat.Name)
	return err
}

// PlaceholderLiveUserIDs returns Facebook user ids whose live contact or
// one-to-one chat still has a placeholder display name.
func (s *Store) PlaceholderLiveUserIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT fb_thread_key FROM chats
		WHERE kind = 'individual' AND fb_thread_key > 0
		  AND (
			lower(trim(name)) IN ('username', 'unknown', '-')
			OR trim(name) NOT GLOB '*[^0-9]*'
			OR trim(name) = CAST(fb_thread_key AS TEXT)
		  )
		UNION
		SELECT CAST(substr(id, 9) AS INTEGER) FROM chats
		WHERE kind = 'individual'
		  AND id LIKE 'fb:live:%'
		  AND id NOT LIKE 'fb:live:group:%'
		  AND substr(id, 9) GLOB '[0-9]*'
		  AND substr(id, 9) NOT GLOB '*[^0-9]*'
		  AND (
			lower(trim(name)) IN ('username', 'unknown', '-')
			OR trim(name) NOT GLOB '*[^0-9]*'
			OR trim(name) = substr(id, 9)
		  )
		UNION
		SELECT CAST(substr(id, 5) AS INTEGER) FROM contacts
		WHERE id LIKE 'fbp:%'
		  AND substr(id, 5) GLOB '[0-9]*'
		  AND substr(id, 5) NOT GLOB '*[^0-9]*'
		  AND (
			lower(trim(name)) IN ('username', 'unknown', '-')
			OR trim(name) NOT GLOB '*[^0-9]*'
			OR trim(name) = substr(id, 5)
		  )`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		if id > 0 {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

func contactNumericID(id string) string {
	if !strings.HasPrefix(id, "fbp:") {
		return ""
	}
	return strings.TrimPrefix(id, "fbp:")
}

func chatNumericID(id string, threadKey int64) string {
	if threadKey > 0 {
		return strconv.FormatInt(threadKey, 10)
	}
	const prefix = "fb:live:"
	if strings.HasPrefix(id, prefix) && !strings.HasPrefix(id, "fb:live:group:") {
		rest := strings.TrimPrefix(id, prefix)
		if rest != "" && strings.TrimLeftFunc(rest, func(r rune) bool { return r >= '0' && r <= '9' }) == "" {
			return rest
		}
	}
	return ""
}

// PlaceholderDisplayName reports whether name is missing, the literal
// "username", "Unknown" or "-", or the numeric Facebook id for this person.
func PlaceholderDisplayName(name, numericID string) bool {
	name = strings.TrimSpace(name)
	if name == "" || name == "-" || strings.EqualFold(name, "username") || strings.EqualFold(name, "unknown") {
		return true
	}
	return numericID != "" && name == numericID
}

// PlaceholderPersonName is PlaceholderDisplayName for a person or a
// one-to-one chat, where any bare number is an id and not a name. Groups may
// be titled with digits only ("2024"), so this rule is not used for them.
func PlaceholderPersonName(name, numericID string) bool {
	if PlaceholderDisplayName(name, numericID) {
		return true
	}
	name = strings.TrimSpace(name)
	return strings.TrimLeftFunc(name, func(r rune) bool { return r >= '0' && r <= '9' }) == ""
}

// placeholderChatName applies the group or person placeholder rule to a chat.
func placeholderChatName(kind, name, liveJID string, threadKey int64, id string) bool {
	if kind == "group" {
		return PlaceholderGroupTitle(name, groupTitleUser(liveJID, threadKey))
	}
	return PlaceholderPersonName(name, chatNumericID(id, threadKey))
}

// preferDisplayName reports whether newName should replace oldName.
// numericID is the Facebook user id, when the row has one.
func preferDisplayName(numericID, oldName, newName string) bool {
	newName = strings.TrimSpace(newName)
	oldName = strings.TrimSpace(oldName)
	if newName == "" || strings.EqualFold(newName, "username") || newName == oldName {
		return false
	}
	if !PlaceholderPersonName(oldName, numericID) && PlaceholderPersonName(newName, numericID) {
		return false
	}
	return true
}

// ChatIDForThreadKey maps a Facebook thread key to the chat it belongs to (the key itself when unknown).
func (s *Store) ChatIDForThreadKey(ctx context.Context, key int64) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM chats WHERE fb_thread_key = ? ORDER BY encrypted DESC LIMIT 1`, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Sprint(key), nil
	}
	return id, err
}

func (s *Store) UpsertMessages(ctx context.Context, msgs []Message) error {
	return s.upsertMessages(ctx, msgs, nil)
}

// upsertMessages stores msgs in one transaction. after, when set, runs in that
// transaction with the last feed position before it: every message this call
// inserted has a later one.
func (s *Store) upsertMessages(ctx context.Context, msgs []Message, after func(tx *sql.Tx, before int64) error) error {
	return s.upsertMessagesMode(ctx, msgs, after, false)
}

// upsertMessagesRequireChats stores msgs only while their chats still exist.
// Live linking deletes the separate live chat, so checking inside the write
// transaction keeps a concurrent message from surviving under that deleted id.
func (s *Store) upsertMessagesRequireChats(ctx context.Context, msgs []Message, after func(tx *sql.Tx, before int64) error) error {
	return s.upsertMessagesMode(ctx, msgs, after, true)
}

func (s *Store) upsertMessagesMode(ctx context.Context, msgs []Message, after func(tx *sql.Tx, before int64) error, requireChats bool) error {
	if len(msgs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if requireChats {
		seen := make(map[string]bool, len(msgs))
		for _, m := range msgs {
			if seen[m.ChatID] {
				continue
			}
			seen[m.ChatID] = true
			var one int
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM chats WHERE id = ?`, m.ChatID).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("chat %q: %w", m.ChatID, ErrNotFound)
			}
			if err != nil {
				return err
			}
		}
	}
	var before int64
	if after != nil {
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM feed_arrivals`).Scan(&before); err != nil {
			return err
		}
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO messages (chat_id, id, sender_id, from_me, ts, text, text_folded, kind, intent) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, id) DO UPDATE SET
			sender_id = excluded.sender_id,
			from_me = excluded.from_me,
			ts = CASE WHEN ts <= 0 AND excluded.ts > 0 THEN excluded.ts ELSE ts END,
			text = CASE WHEN `+replaceMessageText+` THEN excluded.text ELSE text END,
			text_folded = CASE WHEN `+replaceMessageText+` THEN excluded.text_folded ELSE text_folded END,
			kind = CASE WHEN `+unrevisedMessage+` THEN excluded.kind ELSE kind END,
			intent = CASE WHEN `+replaceMessageText+` THEN excluded.intent ELSE intent END
		WHERE sender_id IS NOT excluded.sender_id OR from_me IS NOT excluded.from_me
			OR (ts <= 0 AND excluded.ts > 0)
			OR (`+unrevisedMessage+` AND kind IS NOT excluded.kind)
			OR (`+replaceMessageText+` AND (text IS NOT excluded.text
				OR text_folded IS NOT excluded.text_folded OR intent IS NOT excluded.intent))`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	var unsent []MessageKey
	for _, m := range msgs {
		m.SenderID = s.CanonicalContactID(m.SenderID)
		label := intent.Other
		if m.Kind == "unsent" {
			m.Text = ""
			unsent = append(unsent, MessageKey{ChatID: m.ChatID, MessageID: m.ID})
		} else {
			label = s.messageIntent(m.Text)
		}
		if _, err = stmt.ExecContext(ctx, m.ChatID, m.ID, m.SenderID, m.FromMe, m.TS, m.Text, Fold(m.Text), m.Kind, label); err != nil {
			return err
		}
	}
	if len(unsent) > 0 {
		for _, k := range unsent {
			if err = clearUnsentIndexes(ctx, tx, k.ChatID, k.MessageID); err != nil {
				return err
			}
		}
	}
	if after != nil {
		if err = after(tx, before); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if len(unsent) > 0 {
		s.dropVectorCache()
		s.dropVisualCache()
	}
	return nil
}

// A plain snapshot has no revision time. It cannot supersede a known edit
// or bring back text after an unsend. Only explicit revision events can do so.
const (
	unrevisedMessage   = `edited_ts <= 0 AND kind != 'unsent'`
	replaceMessageText = `(` + unrevisedMessage + `) AND (excluded.text != '' OR excluded.kind = 'unsent')`
)

func (s *Store) Chat(ctx context.Context, id string) (*Chat, error) {
	rows, err := s.db.QueryContext(ctx, chatSelect+` WHERE c.id = ?`, id)
	if err != nil {
		return nil, err
	}
	chats, err := scanChats(rows)
	if err != nil {
		return nil, err
	}
	if len(chats) == 0 {
		return nil, fmt.Errorf("chat %q: %w", id, ErrNotFound)
	}
	return &chats[0], nil
}

// chatSelect fills in a missing name from the contact, a missing snippet from the
// newest stored message, and the number of messages received after the last read
// point.
const chatSelect = `
	SELECT c.id, c.fb_thread_key, c.live_jid, c.link_confirmed, c.kind, c.encrypted,
		COALESCE(NULLIF(c.name, ''), ct.name, '') AS name,
		MAX(c.last_activity, COALESCE(m.ts, 0)) AS last_activity, c.last_read,
		COALESCE(CASE WHEN m.ts >= c.last_activity THEN NULLIF(m.text, '') END, NULLIF(c.snippet, ''), m.text, '') AS snippet,
		(SELECT COUNT(*) FROM messages u WHERE u.chat_id = c.id AND u.from_me = 0 AND u.ts > c.last_read AND u.kind != 'system') AS unread,
		COALESCE(m.intent, '') AS latest_intent
	FROM chats c
	LEFT JOIN contacts ct ON ct.id = c.id
	LEFT JOIN messages m ON m.rowid = (SELECT rowid FROM messages WHERE chat_id = c.id ORDER BY ts DESC, id DESC LIMIT 1)`

func scanChats(rows *sql.Rows) ([]Chat, error) {
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		if err := rows.Scan(&c.ID, &c.FBThreadKey, &c.LiveJID, &c.LinkConfirmed, &c.Kind, &c.Encrypted, &c.Name,
			&c.LastActivity, &c.LastRead, &c.Snippet, &c.UnreadMessages, &c.LatestIntent); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ChatCursor is the position of the last chat on a page. The zero value starts
// at the newest chat.
type ChatCursor struct {
	LastActivity int64
	ID           string
}

// IsZero reports whether the cursor points before the first page.
func (c ChatCursor) IsZero() bool { return c.LastActivity == 0 && c.ID == "" }

// ChatQuery selects a page of chats. ContactTag, when set, keeps chats that
// involve a person who has that tag.
type ChatQuery struct {
	Filter     string
	Label      string
	ContactTag string
	After      ChatCursor
	Limit      int
}

// ListChats returns chats newest first. filter: all | unread | groups | individual.
// label, when set, keeps chats that carry that label. after is the last chat of
// the previous page.
func (s *Store) ListChats(ctx context.Context, filter, label string, after ChatCursor, limit int) ([]Chat, error) {
	return s.QueryChats(ctx, ChatQuery{Filter: filter, Label: label, After: after, Limit: limit})
}

// QueryChats is ListChats with an optional contact tag filter. A chat matches
// the tag when its id is a tagged contact, or a tagged contact is a participant,
// a group member, or sent a message in the chat.
func (s *Store) QueryChats(ctx context.Context, q ChatQuery) ([]Chat, error) {
	limit := clampLimit(q.Limit)
	filter := q.Filter
	label := q.Label
	after := q.After
	if label != "" {
		var err error
		label, err = NormalizeLabel(label)
		if err != nil {
			return nil, err
		}
	}
	query := chatSelect
	var where []string
	var args []any
	switch filter {
	case "groups":
		where = append(where, "c.kind = 'group'")
	case "individual":
		where = append(where, "c.kind = 'individual'")
	}
	if label != "" {
		where = append(where, "EXISTS (SELECT 1 FROM chat_labels l WHERE l.chat_id = c.id AND l.label = ?)")
		args = append(args, label)
	}
	if strings.TrimSpace(q.ContactTag) != "" {
		tag, err := ParseContactTag(q.ContactTag)
		if err != nil {
			return nil, err
		}
		where = append(where, chatHasTaggedContact)
		args = append(args, tag.String())
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query = `SELECT * FROM (` + query + `) WHERE 1=1`
	if !after.IsZero() {
		query += ` AND (last_activity < ? OR (last_activity = ? AND id > ?))`
		args = append(args, after.LastActivity, after.LastActivity, after.ID)
	}
	if filter == "unread" {
		query += ` AND unread > 0`
	}
	query += ` ORDER BY last_activity DESC, id ASC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out, err := scanChats(rows)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]Chat, 0)
	}
	if err = s.attachLabels(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// MessageCursor is the position of a message in a chat, for paging backwards.
// The zero value starts at the newest message.
type MessageCursor struct {
	TS int64
	ID string
}

// IsZero reports whether the cursor points past the newest message.
func (c MessageCursor) IsZero() bool { return c.TS == 0 && c.ID == "" }

// MessageRange selects a page of one chat, oldest first in the result.
type MessageRange struct {
	ChatID string
	Since  int64 // only messages with ts >= Since; 0 for no lower bound
	Until  int64 // only messages with ts < Until; 0 for no upper bound
	Before MessageCursor
	// After keeps messages newer than the cursor. With After or Forward the
	// page is the oldest Limit messages that match, not the newest.
	After   MessageCursor
	Forward bool
	Intent  string
	Limit   int
}

// Messages returns up to Limit messages of a chat older than Before and no older
// than Since, oldest first.
func (s *Store) Messages(ctx context.Context, r MessageRange) ([]Message, error) {
	where := []string{"chat_id = ?"}
	args := []any{r.ChatID}
	if r.Since > 0 {
		where = append(where, "ts >= ?")
		args = append(args, r.Since)
	}
	if r.Until > 0 {
		where = append(where, "ts < ?")
		args = append(args, r.Until)
	}
	if r.Intent != "" {
		where = append(where, "intent = ?")
		args = append(args, r.Intent)
	}
	if !r.Before.IsZero() {
		where = append(where, "(ts < ? OR (ts = ? AND id < ?))")
		args = append(args, r.Before.TS, r.Before.TS, r.Before.ID)
	}
	forward := r.Forward || !r.After.IsZero()
	if !r.After.IsZero() {
		where = append(where, "(ts > ? OR (ts = ? AND id > ?))")
		args = append(args, r.After.TS, r.After.TS, r.After.ID)
	}
	order := "ts DESC, id DESC"
	if forward {
		order = "ts ASC, id ASC"
	}
	args = append(args, clampLimit(r.Limit))
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+messageColumns+` FROM messages
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	if forward {
		return msgs, nil
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// OldestTS returns the timestamp of the oldest stored message, or 0 when the
// chat has no messages, which is what a backfill wants as its stop condition.
func (s *Store) OldestTS(ctx context.Context, chatID string) (int64, error) {
	var ts sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MIN(ts) FROM messages WHERE chat_id = ?`, chatID).Scan(&ts)
	return ts.Int64, err
}

// LatestTS returns the timestamp of the newest stored message, or 0 when the
// chat has none.
func (s *Store) LatestTS(ctx context.Context, chatID string) (int64, error) {
	var ts sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(ts) FROM messages WHERE chat_id = ?`, chatID).Scan(&ts)
	return ts.Int64, err
}

// messageColumns is the column list scanMessage reads, in order. Queries that
// scan a message with scanMessage must select these columns and nothing else
// before them.
const messageColumns = "chat_id, id, sender_id, from_me, ts, text, kind, edited_ts, intent"

func prefixedColumns(prefix, columns string) string {
	parts := strings.Split(columns, ", ")
	for i, part := range parts {
		parts[i] = prefix + part
	}
	return strings.Join(parts, ", ")
}

// scanner is the common piece of *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

func scanMessage(sc scanner) (Message, error) {
	var m Message
	err := sc.Scan(&m.ChatID, &m.ID, &m.SenderID, &m.FromMe, &m.TS, &m.Text, &m.Kind, &m.EditedTS, &m.Intent)
	return m, err
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type SearchQuery struct {
	Text             string
	ChatID           string
	ChatIDs          []string
	SenderID         string
	ContactTag       string
	ExcludeChatIDs   map[string]bool
	ExcludeSenderIDs map[string]bool // incoming messages, including group participants
	ExactPhrase      bool            // one contiguous literal instead of independent words
	Since            int64
	Until            int64
	Before           SearchCursor
	Intent           string
	Limit            int
}

// SearchCursor also has a chat ID because message IDs are only unique within a chat.
type SearchCursor struct {
	MessageCursor
	ChatID string
}

// Search matches every word as a substring across message text and any locally
// extracted OCR, document, or transcript text, case- and diacritic-insensitive,
// newest first.
//
// Folded words of three characters or more use the trigram index when available.
// Shorter words and builds without FTS5 search the same folded text directly.
func (s *Store) Search(ctx context.Context, q SearchQuery) ([]Message, error) {
	words := strings.Fields(q.Text)
	if len(words) == 0 {
		return nil, ErrEmptyQuery
	}
	if q.ExactPhrase {
		words = []string{strings.TrimSpace(q.Text)}
	}
	where := []string{"m.kind != 'unsent'"}
	args := []any{}
	var fts []string
	var terms, short []any
	for _, w := range words {
		w = Fold(w)
		terms = append(terms, w)
		if s.fts && utf8.RuneCountInString(w) >= 3 && !strings.ContainsRune(w, 0) {
			fts = append(fts, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
			continue
		}
		short = append(short, w)
	}
	chatIDs := q.ChatIDs
	if len(chatIDs) == 0 && q.ChatID != "" {
		chatIDs = []string{q.ChatID}
	}
	if len(chatIDs) == 1 {
		where = append(where, "m.chat_id = ?")
		args = append(args, chatIDs[0])
	} else if len(chatIDs) > 1 {
		where = append(where, "m.chat_id IN ("+placeholders(len(chatIDs))+")")
		for _, id := range chatIDs {
			args = append(args, id)
		}
	}
	where, args = excludeSearchRows(where, args, q.ExcludeChatIDs, q.ExcludeSenderIDs)
	if q.SenderID != "" {
		if q.SenderID == "me" {
			where = append(where, "m.from_me = 1")
		} else {
			ids := s.contactIDsFor(q.SenderID)
			where = append(where, "m.sender_id IN ("+placeholders(len(ids))+")")
			for _, id := range ids {
				args = append(args, id)
			}
		}
	}
	if q.ContactTag != "" {
		where = append(where, `EXISTS (
			SELECT 1 FROM chats c WHERE c.id = m.chat_id AND (
				`+chatHasTaggedContact+`
				OR EXISTS (SELECT 1 FROM chat_labels l WHERE l.chat_id = c.id AND l.label = ?)
			)
		)`)
		args = append(args, q.ContactTag, q.ContactTag)
	}
	if q.Since > 0 {
		where = append(where, "m.ts >= ?")
		args = append(args, q.Since)
	}
	if q.Until > 0 {
		where = append(where, "m.ts < ?")
		args = append(args, q.Until)
	}
	if q.Intent != "" {
		where = append(where, "m.intent = ?")
		args = append(args, q.Intent)
	}
	if !q.Before.IsZero() {
		if q.Before.ChatID != "" {
			where = append(where, "(m.ts, m.chat_id, m.id) < (?, ?, ?)")
			args = append(args, q.Before.TS, q.Before.ChatID, q.Before.ID)
		} else {
			where = append(where, "(m.ts, m.id) < (?, ?)")
			args = append(args, q.Before.TS, q.Before.ID)
		}
	}
	const order = " ORDER BY m.ts DESC, m.chat_id DESC, m.id DESC LIMIT ?"
	columns := prefixedColumns("m.", messageColumns)
	limit := clampLimit(q.Limit)

	// Check whether any extracted media text rows exist before doing extra work.
	var hasMediaText bool
	_ = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message_media_text WHERE text_folded != '')`).Scan(&hasMediaText)

	if len(fts) > 0 && q.SenderID == "" && q.Intent == "" && q.ContactTag == "" && len(q.ExcludeChatIDs) == 0 && len(q.ExcludeSenderIDs) == 0 && len(chatIDs) <= 1 && limit <= 64 && !hasMediaText {
		// A common term can match millions of FTS rows. Check a bounded
		// newest-first slice first; a full page is already the exact result.
		probeArgs := append(append(append([]any{}, args...), 2*limit), terms...)
		probeArgs = append(probeArgs, limit)
		page, err := s.searchRows(ctx, `SELECT `+columns+` FROM (
			SELECT `+columns+`, m.text_folded FROM messages m`+searchWhere(where)+order+
			`) m WHERE `+searchTerms(len(terms))+order, probeArgs...)
		if err != nil || len(page) == limit {
			return page, err
		}
	}

	msgWhere := append([]string{}, where...)
	msgArgs := append([]any{}, args...)
	from := "messages m"
	if len(fts) > 0 {
		from = "messages_fts f JOIN messages m ON m.rowid = f.rowid"
		msgWhere = append(msgWhere, "messages_fts MATCH ?")
		msgArgs = append(msgArgs, strings.Join(fts, " AND "))
	}
	if len(short) > 0 {
		msgWhere = append(msgWhere, searchTerms(len(short)))
		msgArgs = append(msgArgs, short...)
	}
	msgHits, err := s.searchRows(ctx, `SELECT `+columns+` FROM `+from+searchWhere(msgWhere)+order, append(msgArgs, limit)...)
	if err != nil || !hasMediaText {
		return msgHits, err
	}

	// Also search message_media_text (OCR, document text, transcripts) and merge
	// with message hits so every word matches across the combined text of a message.
	mtWhere := append([]string{}, where...)
	mtArgs := append([]any{}, args...)
	var mtFrom string
	if len(fts) > 0 {
		// A multi-word query might span message text + OCR text, so match any
		// FTS term in media_text_fts and verify every term against the combined text.
		mtFrom = "media_text_fts mf JOIN message_media_text mt ON mt.rowid = mf.rowid JOIN messages m ON m.chat_id = mt.chat_id AND m.id = mt.message_id"
		mtWhere = append(mtWhere, "media_text_fts MATCH ?")
		mtArgs = append(mtArgs, strings.Join(fts, " OR "))
	} else {
		mtFrom = "message_media_text mt JOIN messages m ON m.chat_id = mt.chat_id AND m.id = mt.message_id"
		var ors []string
		for _, w := range terms {
			ors = append(ors, "instr(mt.text_folded, ?) > 0")
			mtArgs = append(mtArgs, w)
		}
		mtWhere = append(mtWhere, "("+strings.Join(ors, " OR ")+")")
	}
	mtCands, err := s.searchRows(ctx, `SELECT DISTINCT `+columns+` FROM `+mtFrom+searchWhere(mtWhere)+order, append(mtArgs, limit*3)...)
	if err != nil || len(mtCands) == 0 {
		return msgHits, err
	}
	mtKeys := make([]MessageKey, len(mtCands))
	for i, m := range mtCands {
		mtKeys[i] = MessageKey{ChatID: m.ChatID, MessageID: m.ID}
	}
	mtMap, err := s.MediaTextForMessages(ctx, mtKeys)
	if err != nil {
		return msgHits, nil
	}
	seen := make(map[MessageKey]bool, len(msgHits)+len(mtCands))
	merged := make([]Message, 0, len(msgHits)+len(mtCands))
	for _, m := range msgHits {
		seen[MessageKey{ChatID: m.ChatID, MessageID: m.ID}] = true
		merged = append(merged, m)
	}
	for _, m := range mtCands {
		k := MessageKey{ChatID: m.ChatID, MessageID: m.ID}
		if seen[k] {
			continue
		}
		mt := mtMap[k]
		combined := Fold(m.Text + "\n" + mt.Transcript + "\n" + mt.OCR + "\n" + mt.Doc)
		allMatch := true
		for _, t := range terms {
			if !strings.Contains(combined, t.(string)) {
				allMatch = false
				break
			}
		}
		if allMatch {
			seen[k] = true
			merged = append(merged, m)
		}
	}
	if len(merged) == len(msgHits) {
		return msgHits, nil
	}
	sortMessagesNewest(merged)
	if len(merged) > limit {
		merged = merged[:limit]
	}
	return merged, nil
}

func sortMessagesNewest(msgs []Message) {
	for i := 1; i < len(msgs); i++ {
		cur := msgs[i]
		j := i - 1
		for j >= 0 && messageNewer(cur, msgs[j]) {
			msgs[j+1] = msgs[j]
			j--
		}
		msgs[j+1] = cur
	}
}

func messageNewer(a, b Message) bool {
	if a.TS != b.TS {
		return a.TS > b.TS
	}
	if a.ChatID != b.ChatID {
		return a.ChatID > b.ChatID
	}
	return a.ID > b.ID
}

func searchWhere(where []string) string {
	if len(where) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(where, " AND ")
}

func searchTerms(n int) string {
	const term = "instr(m.text_folded, ?) > 0"
	return term + strings.Repeat(" AND "+term, n-1)
}

func (s *Store) searchRows(ctx context.Context, query string, args ...any) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return scanMessages(rows)
}

// clampLimit turns a caller limit into something safe: zero and negative values
// would otherwise mean "no limit" to SQLite (LIMIT -1) or panic make().
func clampLimit(n int) int {
	switch {
	case n <= 0:
		return defaultLimit
	case n > maxLimit:
		return maxLimit
	}
	return n
}

func (s *Store) ContactName(ctx context.Context, id string) string {
	var name string
	_ = s.db.QueryRowContext(ctx, `SELECT name FROM contacts WHERE id = ?`, id).Scan(&name)
	return name
}

type Contact struct {
	ID     string `json:"contact_id"`
	Name   string `json:"name"`
	ChatID string `json:"chat_id,omitempty"`
	Kind   string `json:"kind"` // contact | group
	// Admin is set when this contact is carried as a group roster entry.
	// It is not a property of the contact row.
	Admin bool `json:"-"`
}

// FindContacts matches people and group chats by name, ignoring case and
// diacritics, excluding the account owner's known contact ids.
// An empty name is rejected: a find call that returns the whole
// address book is never what the caller wanted.
func (s *Store) FindContacts(ctx context.Context, name string, limit int) ([]Contact, error) {
	if strings.TrimSpace(name) == "" {
		return nil, ErrEmptyQuery
	}
	// Name resolution never consumes notes, facts or message mentions.
	d, err := s.readDirectory(ctx)
	if err != nil {
		return nil, err
	}
	contacts, _ := d.named(name, "", "")
	return contacts[:min(len(contacts), clampLimit(limit))], nil
}

// SchemaVersion returns the schema version stored in the database.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var version int
	err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	return version, err
}

// IntegrityCheck runs SQLite's full integrity check and returns "ok" or the
// problems it found, joined with semicolons.
func (s *Store) IntegrityCheck(ctx context.Context) (string, error) {
	rows, err := s.db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			return "", err
		}
		problems = append(problems, line)
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	return strings.Join(problems, "; "), nil
}

// Counts is a summary of the archive. Unread counts only messages received from
// someone else after the chat's last read point.
type Counts struct {
	Chats, Encrypted, Messages, Contacts int
	OldestTS, NewestTS                   int64
	UnreadChats, UnreadMessages          int
}

func (s *Store) Counts(ctx context.Context) (Counts, error) {
	var c Counts
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM chats),
		(SELECT COUNT(*) FROM chats WHERE encrypted = 1),
		(SELECT COUNT(*) FROM messages),
		(SELECT COUNT(*) FROM contacts),
		(SELECT COALESCE(MIN(ts), 0) FROM messages),
		(SELECT COALESCE(MAX(ts), 0) FROM messages),
		(SELECT COUNT(*) FROM chats ch WHERE EXISTS (
			SELECT 1 FROM messages m WHERE m.chat_id = ch.id AND m.from_me = 0 AND m.ts > ch.last_read AND m.kind != 'system')),
		(SELECT COUNT(*) FROM messages m JOIN chats ch ON ch.id = m.chat_id
			WHERE m.from_me = 0 AND m.ts > ch.last_read AND m.kind != 'system')`).Scan(
		&c.Chats, &c.Encrypted, &c.Messages, &c.Contacts,
		&c.OldestTS, &c.NewestTS, &c.UnreadChats, &c.UnreadMessages)
	return c, err
}

// Apply visibility before LIMIT and cursor generation, even for group-only authors.
func excludeSearchRows(where []string, args []any, chats, senders map[string]bool) ([]string, []any) {
	if len(chats) > 0 {
		where = append(where, "m.chat_id NOT IN ("+placeholders(len(chats))+")")
		for id := range chats {
			args = append(args, id)
		}
	}
	if len(senders) > 0 {
		where = append(where, "(m.from_me = 1 OR coalesce(m.sender_id, '') NOT IN ("+placeholders(len(senders))+"))")
		for id := range senders {
			args = append(args, id)
		}
	}
	return where, args
}
