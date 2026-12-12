package report

import (
	"context"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
)

// WalkRecentAttempts supplies a bounded startup hint, never an admission check.
// It reads metadata through records_time; scheduling does not query the report
// database per discovery. Retries/revisits remain separate input rows.
func (s *Store) WalkRecentAttempts(ctx context.Context, limit int, visit func([]string) error) (int, error) {
	if limit < 1 || limit > 262144 || visit == nil {
		return 0, fmt.Errorf("recent attempt preload must be bounded to 1–262144 rows")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT uri FROM saved_records ORDER BY ts DESC,key DESC LIMIT ?", limit)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	count := 0
	batch := make([]string, 0, 128)
	for rows.Next() {
		var uri string
		if err = rows.Scan(&uri); err != nil {
			return count, err
		}
		if err = s.policy.Check(uri); err != nil {
			if errors.Is(err, protection.ErrBlocked) {
				continue
			}
			return count, err
		}
		batch = append(batch, uri)
		count++
		if len(batch) == 128 {
			if err = visit(batch); err != nil {
				return count, err
			}
			batch = make([]string, 0, 128)
		}
	}
	if err = rows.Err(); err != nil {
		return count, err
	}
	if len(batch) > 0 {
		if err = visit(batch); err != nil {
			return count, err
		}
	}
	return count, nil
}
