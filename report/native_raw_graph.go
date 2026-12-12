package report

import (
	"context"
	"database/sql"
	"errors"
)

// CommitNativeRawEdges makes incoming-link protection evidence durable before
// the producing analysis publishes discoveries. URL accounting remains owned by
// the native frontier: these set-valued edges do not increment URL counts or
// advance any source-projection watermark. Replays are idempotent.
func (s *Store) CommitNativeRawEdges(ctx context.Context, edges []URL) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(edges) > 128 {
		return errors.New("bounded raw graph batch required")
	}
	if len(edges) == 0 {
		return nil
	}
	var refs []string
	for _, edge := range edges {
		if _, _, err := Normalize(edge.URI); err != nil {
			return err
		}
		refs = append(refs, edge.URI)
		if edge.Origin != "" {
			if _, _, err := Normalize(edge.Origin); err != nil {
				return err
			}
			refs = append(refs, edge.Origin)
		}
	}
	return s.policy.GuardMany(refs, func() error {
		return s.batch(ctx, func(tx *sql.Tx) error {
			var active int
			if err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='native-url-accounting-mode'`).Scan(&active); err != nil {
				return err
			}
			if active != 1 {
				return errors.New("native raw graph requires native URL accounting")
			}
			cache := newWriteCache()
			defer cache.close()
			if err := applySourceGraphTx(ctx, tx, cache, []SourceReport{{Sequence: 1, AccountURLs: true, Edges: edges}}, 0); err != nil {
				return err
			}
			s.writer.nativeTxAdvanced = true
			return nil
		})
	})
}
