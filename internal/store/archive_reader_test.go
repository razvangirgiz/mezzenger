package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestArchiveReaderConsistentWAL(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "in use.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	w, err := Open(path)
	must(err)
	defer w.Close()
	must(w.UpsertChat(ctx, Chat{ID: "one", Kind: "group", Name: "Test"}))
	r, err := NewArchiveReader(ctx, path)
	must(err)
	check := func(st *Store, want bool) {
		t.Helper()
		rules, err := st.ArchiveVisibility(ctx)
		must(err)
		msgs, err := st.Search(ctx, SearchQuery{Text: "Alpine"})
		must(err)
		if rules.PrivateChats["one"] != want || (len(msgs) == 1) != want {
			t.Fatalf("snapshot: private %v messages %d want both %v", rules.PrivateChats["one"], len(msgs), want)
		}
	}
	must(r.Read(ctx, func(st *Store) error {
		check(st, false)
		_, err := w.SetChatLabel(ctx, "one", "private")
		must(err)
		must(w.UpsertMessages(ctx, []Message{{ChatID: "one", ID: "later", TS: 123, Kind: "text", Text: "Alpine"}}))
		// Even when a writer commits between lookups, do not mix the old
		// visibility rules with newer text or vice versa.
		check(st, false)
		return nil
	}))
	must(r.Read(ctx, func(st *Store) error {
		check(st, true)
		if _, err := st.db.snapshot.ExecContext(ctx, "DELETE FROM messages"); err == nil {
			t.Fatal("SQLite write succeeded")
		}
		if err := st.UpsertChat(ctx, Chat{ID: "forbidden"}); err == nil {
			t.Fatal("store write succeeded")
		}
		return nil
	}))
}

func TestArchiveReaderClosedFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "plain.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	st, err := Open(path)
	must(err)
	must(st.Close())
	// A literal file name must not inject SQLite URI options.
	literal := filepath.Join(dir, "archive ?mode=rw#fragment.db")
	must(os.Rename(path, literal))
	must(os.Chmod(literal, 0400))
	before, err := os.Stat(literal)
	must(err)
	original, err := os.ReadFile(literal)
	must(err)
	r, err := NewArchiveReader(ctx, literal)
	must(err)
	after, err := os.Stat(literal)
	must(err)
	got, err := os.ReadFile(literal)
	must(err)
	items, err := os.ReadDir(dir)
	must(err)
	if len(items) != 1 || !bytes.Equal(original, got) || !after.ModTime().Equal(before.ModTime()) || before.Mode() != after.Mode() {
		t.Fatalf("archive modified: %v, %v, files %v", before, after, items)
	}
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		must(os.WriteFile(literal+suffix, nil, 0600))
		if _, err := NewArchiveReader(ctx, literal); err == nil {
			t.Errorf("accepted lone %s", suffix)
		}
		must(os.Remove(literal + suffix))
	}
	must(os.Rename(literal, path))
	must(os.WriteFile(literal, original, 0600))
	if err := r.Read(ctx, func(*Store) error { return nil }); err == nil {
		t.Error("accepted replacement file")
	}
}

func TestArchiveReaderRejectsUnknownArchives(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "unknown.db")
	missing := filepath.Join(dir, "missing.db")
	link := filepath.Join(dir, "alias.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", ":memory:", "relative.db", "file:" + path, dir, missing, link} {
		if _, err := NewArchiveReader(ctx, bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing db created: %v", err)
	}
	if _, err := st.db.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := NewArchiveReader(ctx, path); err == nil {
		t.Error("opened outdated schema")
	}
	if v, err := st.SchemaVersion(ctx); err != nil || v != 1 {
		t.Errorf("archive migrated: %d %v", v, err)
	}
}
