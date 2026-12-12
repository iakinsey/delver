package frontiercodec

import (
	"context"
	"database/sql"
	"errors"
)

type sqliteReadView struct{ tx *sql.Tx }

func (s *SQLite) ReadView(ctx context.Context) (ReadView, error) {
	tx, err := s.reads.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	// BEGIN is deferred: pin the committed version now, before a concurrent write.
	var n int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil {
		tx.Rollback()
		return nil, err
	}
	return &sqliteReadView{tx}, nil
}
func (v *sqliteReadView) Close() error {
	err := v.tx.Rollback()
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}
func (v *sqliteReadView) Get(ctx context.Context, key []byte) ([]byte, error) {
	var out []byte
	err := v.tx.QueryRowContext(ctx, "SELECT v FROM records WHERE k=?", key).Scan(&out)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return out, err
}
func (v *sqliteReadView) Scan(ctx context.Context, prefix, after []byte, limit int) (out []Record, err error) {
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
	rows, err := v.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row Record
		if err = rows.Scan(&row.Key, &row.Value); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
