package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveConceptFormBounds(t *testing.T) {
	valid := make([][]string, 18)
	for i := range valid {
		valid[i] = strings.Fields(strings.Repeat("tren ", 16))
	}
	valid[0][0] = strings.Repeat("Ș", 40)
	words, err := archiveForms(valid)
	if err != nil || words.mask("tren TREn, tren") != 1 || words.mask("antrenament") != 0 {
		t.Fatalf("validation or repeated form failed: %v", err)
	}
	for _, bad := range [][][]string{nil, append(valid, []string{"ok"}), {append(valid[0], "ok")}, {{}}, {{""}}, {{strings.Repeat("Ș", 41)}}, {{"a b"}}, {{"x' OR 1=1"}}, {{"a\x00b"}}, {{".*"}}} {
		if _, err := archiveForms(bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestArchiveConceptSnapshot(t *testing.T) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "concept.db")
	w, err := Open(path)
	must(err)
	defer w.Close()
	groups := [][]string{{"măsură", "measure"}}
	if _, _, err := w.ArchiveConcepts(ctx, groups, 0, 0, 5); err == nil {
		t.Fatal("accepted a writer")
	}
	for _, id := range []string{"hidden", "open", "public"} {
		must(w.UpsertChat(ctx, Chat{ID: id, Kind: "individual", Name: id}))
	}
	must(w.UpsertContact(ctx, "hidden-peer", "Ana"))
	must(w.UpsertMessages(ctx, []Message{
		{ChatID: "hidden", ID: "peer", TS: 5, SenderID: "old-id", Kind: "text", Text: "other"},
		{ChatID: "hidden", ID: "same", TS: 9, FromMe: true, SenderID: "me", Kind: "text", Text: "secret measure"},
		{ChatID: "open", ID: "same", TS: 9, FromMe: true, SenderID: "me", Kind: "text", Text: "masura"},
		{ChatID: "open", ID: "repeat", TS: 8, FromMe: true, SenderID: "me", Kind: "text", Text: "MEASURE"},
		{ChatID: "public", ID: "different", TS: 7, SenderID: "public", Kind: "text", Text: "measure"},
		{ChatID: "public", ID: "oversize", TS: 10, SenderID: "public", Kind: "text", Text: "MEASURE " + strings.Repeat("a", 65536)},
	}))
	_, err = w.db.Exec("INSERT INTO contact_aliases(alias_id,contact_id) VALUES('old-id','hidden-peer')")
	must(err)
	_, err = w.SetContactTag(ctx, "hidden-peer", "no-catchup")
	must(err)
	r, err := NewArchiveReader(ctx, path)
	must(err)
	check := func(s *Store, wantMore bool) {
		t.Helper()
		// The hidden contact only authored a message before the selected period.
		out, more, err := s.ArchiveConcepts(ctx, groups, 7, 11, 2)
		must(err)
		if !out.LexicalCapped || more != wantMore || len(out.Hits) != 2 || out.Hits[0].Message.ChatID != "open" || out.Hits[1].Message.ChatID != "public" {
			t.Fatalf("unexpected search %+v more=%v", out, more)
		}
	}
	must(r.Read(ctx, func(s *Store) error {
		check(s, true)
		_, err := w.SetChatLabel(ctx, "open", "private")
		must(err)
		must(w.UpsertMessages(ctx, []Message{{ChatID: "open", ID: "new", TS: 10, Kind: "text", Text: "measure"}}))
		check(s, true)
		return nil
	}))
	must(r.Read(ctx, func(s *Store) error {
		out, more, err := s.ArchiveConcepts(ctx, groups, 7, 10, 2)
		must(err)
		if out.LexicalCapped || more || len(out.Hits) != 1 || out.Hits[0].Message.ChatID != "public" {
			t.Fatalf("unexpected post-commit search %+v", out)
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, _, err := s.ArchiveConcepts(cancelled, groups, 0, 0, 2); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled search: %v", err)
		}
		return nil
	}))
}

func TestArchiveConceptDiversityKeepsCorroboration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ranking.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, id := range []string{"a", "b"} {
		if err := w.UpsertChat(ctx, Chat{ID: id, Kind: "individual"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.UpsertMessages(ctx, []Message{
		{ChatID: "a", ID: "one", TS: 1, Kind: "text", Text: "Călătorie metrou miercuri"},
		{ChatID: "a", ID: "two", TS: 2, Kind: "text", Text: "Călătorie cu metrou joi"},
		{ChatID: "b", ID: "weak", TS: 3, Kind: "text", Text: "călătorie"},
	}); err != nil {
		t.Fatal(err)
	}
	reader, err := NewArchiveReader(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Read(ctx, func(s *Store) error {
		out, more, err := s.ArchiveConcepts(ctx, [][]string{{"calatorie"}, {"metrou"}}, 0, 0, 2)
		if err != nil {
			return err
		}
		if len(out.Hits) != 2 || !more || out.Hits[0].Message.ID != "two" || out.Hits[1].Message.ID != "one" {
			t.Errorf("weak repetition displaced a stronger match: %+v", out.Hits)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
