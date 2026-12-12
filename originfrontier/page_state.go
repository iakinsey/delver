package originfrontier

import (
	"context"
	"database/sql"
	"errors"
)

const pageTotalsSchema = `CREATE TABLE IF NOT EXISTS page_totals(id INTEGER PRIMARY KEY CHECK(id=1),pending INTEGER NOT NULL DEFAULT 0,completed INTEGER NOT NULL DEFAULT 0,purged INTEGER NOT NULL DEFAULT 0,failed INTEGER NOT NULL DEFAULT 0);INSERT OR IGNORE INTO page_totals(id) VALUES(1);`

func (p *PageEvents) Frame(ctx context.Context, sequence int64) (event PageEvent, err error) {
	event.Sequence = sequence
	err = p.view(ctx, func(tx *sql.Tx) error {
		var raw, mask []byte
		if e := tx.QueryRowContext(ctx, "SELECT identity,payload,completed FROM page_events WHERE sequence=?", sequence).Scan(&event.Identity, &raw, &mask); e != nil {
			return e
		}
		if len(raw) > maximumPageEventBytes || len(mask) != 16 {
			return errors.New("invalid page frame")
		}
		copy(event.Completed[:], mask)
		if e := decodeIntoPage(raw, &event.Work); e != nil {
			return e
		}
		if len(event.Work) == 0 || len(event.Work) > 128 {
			return errors.New("invalid page slot count")
		}
		return nil
	})
	return
}
func (p *PageEvents) Counters(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{}
	err := p.view(ctx, func(tx *sql.Tx) error {
		var pending, completed, purged, failed int64
		e := tx.QueryRowContext(ctx, "SELECT pending,completed,purged,failed FROM page_totals WHERE id=1").Scan(&pending, &completed, &purged, &failed)
		out["pending"], out["completed"], out["purged"], out["failed"] = pending, completed, purged, failed
		return e
	})
	return out, err
}

// Views use an independent, query-only WAL connection. The writer pump can be
// syncing a discovery page without stopping cold reads or status counters.
// Both connections share the configured cache budget; neither changes commits.
func (p *PageEvents) view(ctx context.Context, read func(*sql.Tx) error) (err error) {
	defer func() { err = pageTransactionError(ctx, err) }()
	if p.closed.Load() {
		return ErrClosed
	}
	tx, err := p.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var token string
	if err = tx.QueryRowContext(ctx, "SELECT token FROM page_owner WHERE id=1").Scan(&token); err != nil {
		return err
	}
	if token != p.token {
		return ErrFenced
	}
	if err = read(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// database/sql may win the cancellation race by automatically rolling back a
// transaction before Commit. Preserve cancellation as a retryable bounded-pass
// outcome; an unexpected completed transaction with a live context stays fatal.
func pageTransactionError(ctx context.Context, err error) error {
	if errors.Is(err, sql.ErrTxDone) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
