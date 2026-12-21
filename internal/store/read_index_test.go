package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestReadIndexesMigration(t *testing.T) {
	path := t.TempDir() + "/idx.db"
	s := openAt(t, path)
	if _, err := s.db.Exec(`
		DROP INDEX IF EXISTS messages_chat_latest;
		DROP INDEX IF EXISTS messages_intent_arrival;
		DROP INDEX IF EXISTS messages_sender_chat;
		DROP INDEX IF EXISTS message_embeddings_model_chat;
		CREATE INDEX IF NOT EXISTS messages_chat_ts ON messages(chat_id, ts);
		CREATE INDEX IF NOT EXISTS messages_intent ON messages(intent);
		PRAGMA user_version = 13`); err != nil {
		t.Fatal(err)
	}
	must(t, s.Close())

	reopened := openAt(t, path)
	for _, name := range []string{
		"messages_chat_latest",
		"messages_intent_arrival",
		"messages_sender_chat",
		"message_embeddings_model_chat",
	} {
		var got string
		err := reopened.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&got)
		if err != nil || got != name {
			t.Fatalf("index %s: %v", name, err)
		}
	}
	var old string
	err := reopened.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'messages_chat_ts'`).Scan(&old)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("messages_chat_ts still present: %v %q", err, old)
	}
	err = reopened.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'messages_intent'`).Scan(&old)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("messages_intent still present: %v %q", err, old)
	}
	var version int
	if err = reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("version %d, want %d", version, schemaVersion)
	}
}

func TestReadQueriesUseIndexes(t *testing.T) {
	s, ctx := open(t), context.Background()
	for i := 0; i < 30; i++ {
		id := "m" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		must(t, s.UpsertMessages(ctx, []Message{{
			ChatID: "c", ID: id, SenderID: "ana", TS: int64(i + 1), Text: "caut un catel", Kind: "text",
		}}))
	}
	if _, err := s.db.Exec(`ANALYZE`); err != nil {
		t.Fatal(err)
	}
	plans := []struct {
		query string
		args  []any
		index string
	}{
		{
			query: `EXPLAIN QUERY PLAN SELECT rowid FROM messages WHERE chat_id = ? ORDER BY ts DESC, id DESC LIMIT 1`,
			args:  []any{"c"},
			index: "messages_chat_latest",
		},
		{
			query: `EXPLAIN QUERY PLAN SELECT id FROM messages WHERE intent = ? ORDER BY ts DESC, chat_id DESC, id DESC LIMIT 5`,
			args:  []any{"adoption_request"},
			index: "messages_intent_arrival",
		},
		{
			query: `EXPLAIN QUERY PLAN SELECT 1 FROM messages WHERE sender_id = ? AND chat_id = ? AND from_me = 0 LIMIT 1`,
			args:  []any{"ana", "c"},
			index: "messages_sender_chat",
		},
		{
			query: `EXPLAIN QUERY PLAN SELECT e.message_id FROM message_embeddings e WHERE e.model = ? AND e.chat_id = ?`,
			args:  []any{"local-hash-v1:64", "c"},
			index: "message_embeddings_model_chat",
		},
	}
	for _, plan := range plans {
		if got := queryPlan(t, s, plan.query, plan.args...); !strings.Contains(got, plan.index) {
			t.Fatalf("plan for %s:\n%s", plan.index, got)
		}
	}
}

func queryPlan(t *testing.T, s *Store, query string, args ...any) string {
	t.Helper()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		b.WriteString(detail)
		b.WriteByte('\n')
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}
