package frontiercodec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"

	_ "github.com/mattn/go-sqlite3"
)

// This adapter first measures the durable engine primitive. The normalized
// frontier tables and indexed head queries are a separate model experiment;
// key/value engine measurements are not labelled normalized-frontier results.
type SQLite struct {
	db                   *sql.DB
	reads                *sql.DB
	normalized           atomic.Bool
	typedCandidatesReady atomic.Bool
}

func OpenSQLite(path string, budget int64) (*SQLite, error) {
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(path, "frontier.sqlite")}
	db, err := sql.Open("sqlite3", u.String()+fmt.Sprintf("?_journal_mode=WAL&_synchronous=FULL&_secure_delete=on&_busy_timeout=5000&_cache_size=-%d", budget/2/1024))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err = db.Exec("PRAGMA mmap_size=0; CREATE TABLE IF NOT EXISTS records(k BLOB PRIMARY KEY,v BLOB NOT NULL) WITHOUT ROWID"); err != nil {
		db.Close()
		return nil, err
	}
	reads, err := sql.Open("sqlite3", u.String()+fmt.Sprintf("?mode=ro&_busy_timeout=5000&_cache_size=-%d", budget/2/1024))
	if err != nil {
		db.Close()
		return nil, err
	}
	reads.SetMaxOpenConns(1)
	reads.SetMaxIdleConns(1)
	return &SQLite{db: db, reads: reads}, nil
}
func (s *SQLite) Get(ctx context.Context, key []byte) ([]byte, error) {
	var out []byte
	err := s.db.QueryRowContext(ctx, "SELECT v FROM records WHERE k=?", key).Scan(&out)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return out, err
}
func (s *SQLite) Commit(ctx context.Context, mutations []Mutation) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range mutations {
		value := m.Value
		if value == nil {
			value = []byte{}
		}
		if m.Delete {
			_, err = tx.ExecContext(ctx, "DELETE FROM records WHERE k=?", m.Key)
		} else {
			_, err = tx.ExecContext(ctx, "INSERT INTO records VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", m.Key, value)
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *SQLite) Scan(ctx context.Context, prefix, after []byte, limit int) (out []Record, err error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	if prefix == nil {
		prefix = []byte{}
	}
	query := "SELECT k,v FROM records WHERE k>=?"
	args := []interface{}{prefix}
	if upper := prefixEnd(prefix); upper != nil {
		query += " AND k<?"
		args = append(args, upper)
	}
	if len(after) > 0 {
		query += " AND k>?"
		args = append(args, after)
	}
	query += " ORDER BY k LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r Record
		if err := rows.Scan(&r.Key, &r.Value); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *SQLite) Close() error { return errors.Join(s.reads.Close(), s.db.Close()) }
