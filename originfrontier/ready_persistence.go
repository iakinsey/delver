package originfrontier

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/protection"
	"strings"
)

// RestorePage installs an already durable, bounded read into the resident
// scheduler. It does not append another queue entry or create a replay receipt.
// The caller owns cold-directory traversal; this is not a full startup loader.
func (q *ReadyQueue) RestorePage(ctx context.Context, node int, rows []StoredRequest) error {
	if len(q.options.Stores) == 0 || node < 0 || node >= len(q.owners) || len(rows) > 128 {
		return errors.New("invalid durable refill")
	}
	prepared := make([]StoredRequest, 0, len(rows))
	refs := []string{}
	for _, row := range rows {
		if err := q.options.Policy.HealthError(); err != nil {
			return err
		}
		clean, drop, _, err := cleanStoredRequest(row, func(uri string) bool {
			uri = strings.TrimSpace(uri)
			if !(strings.HasPrefix(strings.ToLower(uri), "http://") || strings.HasPrefix(strings.ToLower(uri), "https://")) {
				return false
			}
			return errors.Is(q.options.Policy.Check(uri), protection.ErrBlocked)
		})
		if err != nil {
			return err
		}
		if drop {
			continue
		}
		row = clean
		if q.ownerIndex(row.Work.Site) != node {
			return ErrFenced
		}
		prepared = append(prepared, row)
		refs = append(refs, row.Work.URL, row.Work.Source, row.Work.Scope)
		refs = append(refs, nativeMetadataURLs(row.Work.Extra)...)
		for _, out := range row.Outputs {
			refs = append(refs, protection.PayloadURLs(out.Message)...)
		}
	}
	if len(prepared) == 0 {
		return nil
	}
	if err := q.options.Policy.GuardMany(refs, func() error {
		return q.owners[node].call(ctx, readyCommand{context: ctx, kind: "restore_page", rows: prepared}).err
	}); err != nil {
		return err
	}

	q.signal()
	return nil
}
