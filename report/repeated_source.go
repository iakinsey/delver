package report

// Native repeated-page projection checkpoints belong to the receiving ledger:
// its rows and source cursor commit together. The source frontier does not need
// to reacquire its analysis writer or synchronously acknowledge another DB.
// This optional capability leaves repetition.Writer and worker/queue contracts
// unchanged. It is not activated by the legacy report path.
import (
	"context"
	"database/sql"
	"errors"
	"github.com/iakinsey/delver/repetition"
	"strings"
)

func validRepeatedSource(source string) bool {
	return len(source) > 0 && len(source) <= 256 && !strings.Contains(source, "://")
}
func (s *Store) ensureRepeatedSources() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS repeated_sources(source TEXT PRIMARY KEY,sequence INTEGER NOT NULL)`)
	return err
}
func (s *Store) RepeatedSourceCheckpoint(ctx context.Context, source string) (int64, error) {
	if !validRepeatedSource(source) {
		return 0, errors.New("stable repeated projection source required")
	}
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT sequence FROM repeated_sources WHERE source=?`, source).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// after/through delimit an immutable source stream. Purged gaps may be covered
// by an empty update batch; a caller may never skip an unacknowledged prefix.
func (s *Store) ApplyRepeatedSource(ctx context.Context, source string, after, through int64, updates []repetition.Update) (int64, error) {
	if !validRepeatedSource(source) || after < 0 || through < after || len(updates) > 128 {
		return 0, errors.New("bounded ordered repeated projection required")
	}
	previous := after
	for _, u := range updates {
		if u.Revision <= after || u.Revision < previous || u.Revision > through {
			return 0, errors.New("repeated projection outside source range")
		}
		previous = u.Revision
	}
	filtered, uris, err := filterRepeatedUpdates(s.policy, updates)
	if err != nil {
		return 0, err
	}
	var applied int64
	err = s.policy.GuardMany(uris, func() error {
		return s.coalesced(ctx, func(tx *sql.Tx) error {
			applied = 0 // coalesced transactions may roll back and invoke this closure again.
			err := tx.QueryRowContext(ctx, `SELECT sequence FROM repeated_sources WHERE source=?`, source).Scan(&applied)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if applied < after {
				return errors.New("repeated projection source checkpoint gap")
			}
			if applied >= through {
				return nil
			}
			var revision int64
			if err = tx.QueryRowContext(ctx, `SELECT revision FROM repeated_meta WHERE id=1`).Scan(&revision); err != nil {
				return err
			}
			// A source's watermark is independent of other shards' sequence numbers.
			start := applied
			var epoch string
			changed := false
			for _, u := range filtered {
				if u.Revision <= start {
					continue
				}
				revision++
				u.Revision = revision
				epoch = u.Epoch
				changed = true
				if err = applyRepeatedRows(tx, u); err != nil {
					return err
				}
			}
			if changed {
				if _, err = tx.ExecContext(ctx, `UPDATE repeated_meta SET revision=?,epoch=? WHERE id=1`, revision, epoch); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO repeated_sources(source,sequence) VALUES(?,?) ON CONFLICT(source) DO UPDATE SET sequence=excluded.sequence`, source, through); err != nil {
				return err
			}
			applied = through
			return nil
		})
	})
	return applied, err
}
