package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// dbRouter sends plain reads to a small pool of read-only connections and
// everything else (writes, transactions, RETURNING, PRAGMA) to the single
// writer connection. In WAL mode readers do not wait for a writer, so a burst
// of live sync writes no longer queues every tool call behind it. Without a
// file (":memory:"), reads use the writer: a second connection would be a
// different database.
type dbRouter struct {
	// An archive-only reader pins every lookup to the same snapshot.
	snapshot *sql.Tx
	w        *sql.DB
	r        *sql.DB
}

const readerConns = 4

func openReader(path string) (*sql.DB, error) {
	// No journal_mode here: changing it needs a write. The writer already set
	// WAL, which is stored in the file.
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_busy_timeout=5000&_foreign_keys=on")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(readerConns)
	db.SetMaxIdleConns(readerConns)
	_, _ = db.Exec(`PRAGMA mmap_size = 268435456; PRAGMA cache_size = -32000; PRAGMA temp_store = MEMORY;`)
	return db, nil
}

// readOnlySQL reports a statement that only reads: a SELECT, or a WITH that
// does not end in a write.
func readOnlySQL(query string) bool {
	q := strings.TrimLeft(query, " \t\r\n(")
	if len(q) < 6 {
		return false
	}
	head := strings.ToLower(q[:6])
	switch {
	case head == "select":
		return true
	case strings.HasPrefix(head, "with"):
		l := strings.ToLower(q)
		for _, w := range []string{"insert", "update", "delete", "replace", "returning"} {
			if strings.Contains(l, w) {
				return false
			}
		}
		return true
	}
	return false
}

func (d *dbRouter) pick(query string) *sql.DB {
	if d.r != nil && readOnlySQL(query) {
		return d.r
	}
	return d.w
}

func (d *dbRouter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if d.snapshot != nil {
		return d.snapshot.QueryContext(ctx, query, args...)
	}
	return d.pick(query).QueryContext(ctx, query, args...)
}

func (d *dbRouter) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if d.snapshot != nil {
		return d.snapshot.QueryRowContext(ctx, query, args...)
	}
	return d.pick(query).QueryRowContext(ctx, query, args...)
}

func (d *dbRouter) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if d.snapshot != nil {
		return nil, errors.New("archive snapshot is read-only")
	}
	return d.w.ExecContext(ctx, query, args...)
}

func (d *dbRouter) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if d.snapshot != nil {
		return nil, errors.New("archive snapshot is read-only")
	}
	return d.w.BeginTx(ctx, opts)
}

func (d *dbRouter) Query(query string, args ...any) (*sql.Rows, error) {
	return d.QueryContext(context.Background(), query, args...)
}

func (d *dbRouter) QueryRow(query string, args ...any) *sql.Row {
	return d.QueryRowContext(context.Background(), query, args...)
}

func (d *dbRouter) Exec(query string, args ...any) (sql.Result, error) {
	return d.ExecContext(context.Background(), query, args...)
}

func (d *dbRouter) Close() error {
	var err error
	if d.r != nil {
		err = d.r.Close()
	}
	if werr := d.w.Close(); err == nil {
		err = werr
	}
	return err
}
