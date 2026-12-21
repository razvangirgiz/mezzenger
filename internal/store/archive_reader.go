package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/intent"
)

// ArchiveReader retains only the identity of the selected archive. A new
// snapshot for every request reads aliases, access rules and content together.
type ArchiveReader struct {
	path string
	file os.FileInfo
}

func NewArchiveReader(ctx context.Context, path string) (*ArchiveReader, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.IndexByte(path, 0) >= 0 {
		return nil, errors.New("an absolute local archive path is required")
	}
	file, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !file.Mode().IsRegular() || file.Size() == 0 {
		return nil, errors.New("expected an existing nonempty regular archive file")
	}
	r := &ArchiveReader{path: path, file: file}
	if err := r.Read(ctx, func(s *Store) error {
		_, err := s.TagChatRules(ctx)
		return err
	}); err != nil {
		return nil, fmt.Errorf("invalid read-only archive: %w", err)
	}
	return r, nil
}

func (r *ArchiveReader) files() (os.FileInfo, bool, error) {
	main, err := os.Lstat(r.path)
	if err != nil || !os.SameFile(main, r.file) || !main.Mode().IsRegular() {
		return nil, false, errors.New("archive missing or replaced")
	}
	var sidecars int
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		info, err := os.Lstat(r.path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || suffix == "-journal" {
			return nil, false, errors.New("unsafe archive sidecar or pending recovery")
		}
		sidecars++
	}
	if sidecars == 1 {
		return nil, false, errors.New("live WAL requires both -wal and -shm")
	}
	return main, sidecars == 2, nil
}

// Read runs fn inside one read-only SQLite snapshot. Callers must discard the
// result on any error, including a failed consistency check after fn returns.
func (r *ArchiveReader) Read(ctx context.Context, fn func(*Store) error) error {
	before, wal, err := r.files()
	if err != nil {
		return err
	}
	uri := url.URL{Scheme: "file", Path: r.path}
	dsn := uri.String() + "?mode=ro&_query_only=on&_busy_timeout=1500"
	if !wal {
		// mode=ro alone creates sidecars on a checkpointed WAL archive.
		// Use a single guarded snapshot only when no journal exists.
		dsn += "&immutable=1"
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "PRAGMA trusted_schema=OFF; PRAGMA temp_store=MEMORY"); err != nil {
		return err
	}
	s := &Store{db: &dbRouter{w: db, snapshot: tx}, classify: intent.Rule()}
	version, err := s.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if version != CurrentSchemaVersion {
		return fmt.Errorf("expected archive schema %d, got %d", CurrentSchemaVersion, version)
	}
	for _, table := range []string{"messages", "message_media_text", "contact_aliases", "chat_labels", "contact_tags", "chat_participants", "contacts", "chats"} {
		ok, err := hasTableCtx(ctx, tx, table)
		if err != nil || !ok {
			return fmt.Errorf("missing or unreadable archive table %s", table)
		}
	}
	for _, table := range []string{"messages_fts", "media_text_fts"} {
		ok, err := hasTableCtx(ctx, tx, table)
		if err != nil {
			return err
		}
		if table == "messages_fts" {
			s.fts = ok
		} else if s.fts != ok {
			return errors.New("incomplete archive search indexes")
		}
		if ok {
			if _, err := tx.ExecContext(ctx, "SELECT rowid FROM "+table+" LIMIT 0"); err != nil {
				return err
			}
		}
	}
	if err := s.loadAliases(ctx); err != nil {
		return err
	}
	if err := fn(s); err != nil {
		return err
	}
	after, hasWAL, err := r.files()
	if err != nil {
		return err
	}
	if wal != hasWAL || (!wal && (before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()))) {
		return errors.New("archive changed during read, retry")
	}
	return ctx.Err()
}

// ArchiveDirectChats only resolves names and aliases to visible direct chats.
// Never infer an identity from notes, contacts without a chat, or mentions.
func (s *Store) ArchiveDirectChats(ctx context.Context, name string, limit int) ([]string, bool, error) {
	if strings.TrimSpace(name) == "" {
		return nil, false, ErrEmptyQuery
	}
	d, err := s.readDirectory(ctx)
	if err != nil {
		return nil, false, err
	}
	people, _ := d.named(name, "contact", "")
	var ids []string
	for _, person := range people {
		if person.ChatID == "" || d.hiddenChats[person.ChatID] || d.blocked[person.ID] {
			continue
		}
		if len(ids) == limit {
			return ids, true, nil
		}
		ids = append(ids, person.ChatID)
	}
	return ids, false, nil
}

// ArchiveVisibility uses the directory's full peer resolution. On imports
// without complete rosters a private contact may be identified only by an
// incoming message or a linked live key. Hide the entire direct chat, including
// replies from the owner, and exclude blocked authors from group context.
func (s *Store) ArchiveVisibility(ctx context.Context) (ChatTagRules, error) {
	d, err := s.readDirectory(ctx)
	if err != nil {
		return ChatTagRules{}, err
	}
	for alias := range s.aliases {
		if d.blocked[s.CanonicalContactID(alias)] {
			d.blocked[alias] = true
		}
	}
	return ChatTagRules{PrivateChats: d.hiddenChats, PrivateContacts: d.blocked}, nil
}
