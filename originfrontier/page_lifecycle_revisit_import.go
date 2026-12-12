package originfrontier

import (
	"context"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
)

// Workspace owns the source cursor and keeps both sides settled. Each shard
// receipt commits its bounded portion before the operation advances the page.
func (q *PagedQueue) ImportRevisitMigrationPage(ctx context.Context, identity string, page frontier.RevisitMigrationPage) error {
	if identity == "" || len(identity) > 192 || len(nativeMetadataURLs(identity)) > 0 || page.Scanned < 1 || page.Scanned > 128 || len(page.Records) > page.Scanned || q.options.Lifecycle == nil {
		return errors.New("configured bounded revisit migration page required")
	}
	if q.pageClosing.Load() {
		return ErrClosed
	}
	groups := make([][]legacyFutureRevisit, len(q.backends))
	for _, row := range page.Records {
		if row.Due < 1 || len(row.Origins) > 128 {
			return errors.New("invalid legacy revisit deadline or provenance")
		}
		put, allowed, err := q.preparePageDiscovery(ctx, row.Request, types.Message{})
		if err != nil {
			return err
		}
		if !allowed {
			continue
		}
		put.work.Repeated = row.Repeated && !row.NormalPinned
		node := q.ownerIndex(put.work.Site)
		groups[node] = append(groups[node], legacyFutureRevisit{Work: put.work, Due: row.Due, Origins: row.Origins, NormalPinned: row.NormalPinned})
	}
	// Independent shard transactions retain their own receipts. Retrying a page
	// after a later shard fails repeats no already-committed effects.
	for node, rows := range groups {
		if len(rows) == 0 {
			continue
		}
		native, ok := q.backends[node].(*SpinePageBackend)
		if !ok {
			return errors.New("future revisit import requires native ownership")
		}
		if err := native.Store.importFutureRevisits(ctx, fmt.Sprintf("%s/shard-%d", identity, node), rows); err != nil {
			return err
		}
	}
	q.signalReports()
	return nil
}
